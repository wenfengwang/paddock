# paddock cross-protocol models (811)

## Contents

1. Purpose and scope
2. Routing: passthrough and translation
3. Harnesses and the model catalog
4. Sessions
5. A translated request
6. A translated answer
7. Errors
8. Usage
9. What differs on a translated call
10. Testing
11. What is not covered

"261", "262", "263", "264", "529" and "675" below are the other documents of `design/spec/`.

---

## 1. Purpose and scope

### 1.1 What this document covers

Each harness speaks one protocol to its model: Claude Code sends only Anthropic Messages requests, Codex and Native only OpenAI Responses requests, and Pi either. Forwarding requests unchanged connects a harness only to the providers of its own protocol, so GPT cannot run in Claude Code, Claude cannot run in Codex, and no harness can run Gemini, whose API offers neither protocol. paddock's model endpoint (675 §6) therefore translates a request whose protocol differs from its provider's, and every harness runs every model of the project's model catalog.

This document says:

- when the endpoint forwards a request unchanged and when it translates it (section 2);
- what each harness is told about the catalog's models (section 3);
- how a session uses models of several vendors (section 4);
- what a vendor receives from a translated request and what the harness receives back (sections 5 and 6);
- how errors and usage of translated calls are reported (sections 7 and 8);
- the behavior that differs on a translated call (section 9), and how translation is tested (section 10).

### 1.2 Who gains what

- A user who prefers Claude Code's tools and interaction but wants GPT or Gemini, for its price, its quota or its strengths; and a user of Codex who wants Claude or Gemini.
- Every user who wants Gemini: every harness runs it.
- An always-on agent: its sessions can run on different vendors at once, and a session can be moved to another vendor's model, keeping its conversation, when one vendor limits or fails.

### 1.3 Why the endpoint translates

Every model request of every harness goes only to paddock's model endpoint, and only the endpoint holds the vendors' keys (675 §6, §8.3). An application reaches neither the requests nor the keys, and cannot make a harness speak another protocol. Translation, and the usage of translated calls, can only be the endpoint's.

### 1.4 Terms

| Term              | Meaning                                                                                                                                                                                                |
| ----------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| Inbound protocol  | The protocol of the harness's request to the endpoint, by its path: `/v1/messages` and `/v1/messages/count_tokens` are Anthropic Messages, `/v1/responses` is OpenAI Responses                       |
| Provider protocol | The protocol of the provider's vendor API, by the provider's kind (675 §5.2): `anthropic` (Messages), `openai` (Responses) or `gemini` (the Gemini API's `generateContent`)                          |
| Passthrough       | Forwarding the request's body byte for byte, after the rewrite of 675 §6.4 step 4, and the vendor's bytes back (675 §6.2)                                                                             |
| Translation       | Converting the request into the provider protocol's request with Bifrost, and the vendor's answer back into the inbound protocol's                                                                    |
| Translated model  | For a harness, a model of the catalog whose provider protocol differs from the inbound protocol the harness calls it with                                                                              |

---

## 2. Routing: passthrough and translation

### 2.1 The rule

| Inbound protocol \ provider protocol | `anthropic` | `openai`    | `gemini`    |
| ------------------------------------ | ----------- | ----------- | ----------- |
| Messages, `count_tokens` included    | Passthrough | Translation | Translation |
| Responses                            | Translation | Passthrough | Translation |

1. **The same protocol is always passed through**, although translation could carry it. Translation parses a request into Bifrost's types and serializes it again, and drops what they do not carry: a Responses request translated and sent back to OpenAI loses Codex's `client_metadata`, its session headers (`Session-Id`, `Thread-Id`, `X-Codex-*`) and the grammar of its custom `apply_patch` tool, which becomes a plain function. A harness's request reaches a vendor of its own protocol as the harness sent it.
2. **Only another protocol is translated**, and only in the endpoint.
3. **The endpoint keeps no session state.** Each request is routed by the model its own body names (675 §6.4 step 2). Sessions that use different vendors, and a session that changes its model, are to the endpoint only requests that each pick their own route.

### 2.2 The `gemini` kind

A `gemini` provider (675 §5.2) serves the Gemini API's native `generateContent`. No harness speaks that protocol, so every request to a `gemini` provider is translated. The endpoint does not use Google's OpenAI-compatible layer: it serves only Chat Completions, which Codex no longer sends, its streamed tool calls lack the `index` field, and its usage leaves out thinking tokens.

A vendor may answer with a version name of its own for the model, such as a dated name; paddock routes, lists and records a call under the model id the request named.

---

## 3. Harnesses and the model catalog

### 3.1 Every harness runs every model

Each harness calls the endpoint in one protocol per model:

| Harness     | Inbound protocol                                                               |
| ----------- | ------------------------------------------------------------------------------ |
| Claude Code | Messages                                                                       |
| Codex and Native | Responses                                                                      |
| Pi          | Messages for a model of an `anthropic` provider, Responses for any other model |

The endpoint translates Claude Code requests for `openai` and `gemini` providers, Codex and Native requests for `anthropic` and `gemini` providers, and Pi requests only for `gemini` providers.

The model catalog (264 §3.2) therefore carries no harness: a `Model` gives its name, provider, scope and vendor facts, the catalog routes take no harness filter, and the models of a commit and of a template version must only be in the catalog. Each harness's `ModelEndpoint.provider_models` is the whole catalog (263 §5.5).

### 3.2 What each harness is told about a model

paddock looks up the model metadata of 675 §5.4 by model id for every provider's models alike. A model the metadata does not list runs on the harness's own defaults; no model id is refused for lacking metadata. An adapter receives only the effort levels shared by the vendor and config, not vendor-only levels such as `none` or `minimal`.

- **Claude Code** gets the metadata of every model of the catalog, translated models included (262 §4.2). A translated model offers no fast mode (section 4.3). Claude Code does not know a translated model, so the adapter declares its usable window from the metadata and the output limit of whichever model the session runs (262 §4.2).
- **Codex gets no model metadata.** Codex runs a model it does not know on its own fallback metadata: it calls `apply_patch` through the shell instead of as a custom tool, sends no `text.verbosity` and no `tool_search`, and gives its multi-agent tools as a namespace. paddock never gives Codex the metadata of another model for a model, such as GPT's for Claude or Gemini: with GPT's metadata, Codex sends its deferred tools, such as its subagent tools, which the translation turns into Anthropic `tool_reference` blocks that the vendor refuses with `400`, so no subagent works.
- **Pi** registers each model with the protocol of its `ModelInfo.protocol`, `anthropic` or `openai`, and its project provider's with `ModelEndpoint.provider_protocols` (262 §4.4); a `gemini` provider's models are `openai`, so Pi calls them over Responses.
- **Native** uses Paddock Harness's Responses driver for every provider, with the configured model id and no fallback model or fast mode. The adapter supplies the session's model forwarder, credentials and `Paddock-Session` header, plus effort levels and token limits from `ModelInfo` (262 §4.5). The framework owns the catalog, authorization, routing, translation and metering. Standalone use of the same driver with a caller's Responses service does not involve that catalog or endpoint.

---

## 4. Sessions

### 4.1 The harness is fixed, the model is not

A session's harness is chosen when it is created and never changes (261 §2.1). Its model is config (261 §7): any model of the catalog, given at the create and changed afterwards through the session's or the agent's config (264 §3.8), as for a model of the harness's own protocol. The sessions of one agent may run different harnesses on different vendors' models at once; the endpoint routes each of their requests on its own.

Other model requests a harness makes are routed by their own model too, such as Claude Code's small-model requests, a subagent's model and the classifier requests of its `auto` mode.

### 4.2 Switching vendors within a session

paddock does not refuse a model change on any harness, and the endpoint keeps nothing from one request for the next. Whether a conversation carries over to another vendor's model is the harness's: it sends the whole conversation with every request, and what it sends of an earlier model's reasoning decides whether the new vendor accepts it. Claude Code drops another vendor's reasoning blocks itself: switched to GPT or Gemini, it sends no Claude thinking blocks; switched back to Claude, it sends no `redacted_thinking` block of GPT's and only the text of GPT's thinking. Gemini's signatures travel in tool call ids (section 5, item 7) and are sent to Claude unchanged, where they count no tokens. The switch cases of the smoke matrix (section 10.3) check each harness.

### 4.3 Effort, fast mode and limits

- **Effort.** A harness that takes paddock's metadata offers only the levels the metadata lists for the model. A level reaches the vendor as the vendor's level of the same name. A level the vendor does not offer for the model, which only Codex sends from its fallback metadata, becomes the nearest level the vendor offers; a request to turn reasoning off becomes the vendor's lowest level where the vendor cannot turn it off.
- **Fast mode.** A translated call has no fast mode. `ModelInfo.fast` is false for a model the harness reaches through translation (263 §5.5). The endpoint removes acceleration parameters (`speed: fast` or `service_tier` set to `priority`, `fast` or `ultrafast`) from a translated request and sends it at standard speed; the call's `mode` in usage and in `models.use` is empty.
- **Token limits.** The catalog distinguishes the total capacity (`contextWindow`), an independent input ceiling (`maxInputTokens`) and the single-response output ceiling (`maxOutputTokens`), as defined in 675 §5.4. These are not measurements of a running session. Its `windowTokens` is what the harness reports, which can be smaller than the total. paddock never substitutes a catalog value for this observation. Claude Code gets the input-bounded usable window for a translated model and the output limit for any model. The adapter applies them together at every start and live model change, restoring Claude Code's own defaults for missing limits (262 §4.2). Pi gets the input-bounded usable window and the independent output limit for each registered model, leaving missing values to Pi (262 §4.4). Codex uses its fallback metadata's.

---

## 5. A translated request

The endpoint parses the inbound request into Bifrost's request and builds the vendor's request from it: a field with a counterpart in the provider protocol is converted, and any other is dropped. For the same protocols and model, translation is the same whether the deployment or the project configured the provider (675 §5.1). Beyond that mapping, the endpoint guarantees:

1. **An output limit.** A request to an `anthropic` provider that names no output limit gets `max_tokens`: the model's output limit from the metadata, or 32,000 for a model the metadata does not list. A request that names its own limit keeps it. Codex names none, and without this the translation would send a small default that cuts a long answer short, which Codex takes as a broken stream and retries until the turn fails.
2. **No stored responses.** A request to an `openai` provider carries `store: false`. Every harness sends the whole conversation with each request and needs nothing the vendor keeps; encrypted reasoning still travels back and forth in the conversation (item 7).
3. **No vendor-side state.** A translated request with `previous_response_id` is answered `400`. Translated to another vendor, the field would be dropped and the conversation would silently lose its context. No harness sends it.
4. **No fast mode** (section 4.3).
5. **Hosted search.** A harness's hosted web search becomes the vendor's own where the vendor has one: Claude Code's web search tool becomes OpenAI's `web_search` or Gemini's Google Search, and Codex's `web_search` becomes Anthropic's server-side web search, `web_search_20250305`. A Responses request's `web_search` is removed from a request to a `gemini` provider, since Codex sends it with every request (section 9).
6. **Nothing private to the harness.** The vendor receives no header of the harness, such as `anthropic-beta`, `X-Claude-Code-Session-Id`, `Session-Id` or `X-Codex-*`, and no field private to it: Codex's `client_metadata`, and Claude Code's billing header block of the system prompt and its `safeguards`. The vendor receives its own authentication and protocol headers only. The endpoint still reads `Paddock-Session` (529 §3.1).
7. **Reasoning only to its own vendor.** A vendor's reasoning state travels in a field the harness sends back unchanged: OpenAI's encrypted reasoning in a `redacted_thinking` block on Messages; Gemini's `thoughtSignature` as a suffix of the tool call's id on Messages, and as the `encrypted_content` of a reasoning item on Responses (section 6, item 2), which the translation puts back on the call. The endpoint does not change these values. It pairs such a reasoning item with its call by the item's id, which the call's `call_id` determines, not by its position, since a harness may move it, as Codex does in the history it forks for a subagent: the item goes back right after its call, and an item whose call the request does not hold is dropped. A vendor accepts only its own reasoning, and a Responses answer from Claude carries none (section 6, item 2), so a translated Responses request keeps only the reasoning items that carry Gemini's state, those whose id starts `rs_paddock_` and that have `encrypted_content`, and only on a request to a `gemini` provider; every other reasoning item is dropped before translation. GPT's encrypted reasoning never reaches Claude or Gemini, and Gemini's signatures never reach Claude; nor OpenAI, since the endpoint removes `rs_paddock_` items from a request to an `openai` provider (675 §6.4 step 4). A tool call Gemini did not sign, such as all but the first of its parallel calls or another vendor's call before a model switch, reaches Gemini with Gemini's documented placeholder signature. Claude Code drops another vendor's thinking blocks itself (section 4.2).
8. **Tools loaded by search.** Claude Code sends OpenAI's models some of its tools deferred, to be loaded by the model's search for them. OpenAI answers with a call to such a tool in a namespace of the tool's own name, and refuses the conversation with `400` when the call comes back without it. Messages has no field for a namespace, so the endpoint gives it back on the way to OpenAI: every call to a function that the request defers carries the function's name as its namespace. The tool call's id is the vendor's own.
9. **Prompt caching on Anthropic.** Anthropic caches only what a request marks, and a translated request marks nothing of its own. A request to an `anthropic` provider that marks no cache breakpoint therefore gets automatic caching, a top-level `cache_control`, and one breakpoint on the last text block of the leading system and developer messages, which become Anthropic's system prompt; developer messages later in the conversation are not marked. Both use the vendor's default lifetime. A request that marks any breakpoint of its own is sent as it marks it, so it never holds more than the vendor's four. Without this, Codex on Claude reads 39 to 50 percent of its input from the cache and pays full price for the rest of its stable prefix on every request; with it, about 85 percent.
10. **Reasoning without an effort.** On a Responses request to an `anthropic` provider, a `reasoning` object, even `{}` or a summary preference alone, asks for thinking. Only the Responses effort and summary settings control the translation, not a vendor-specific thinking type or token budget. Without an explicit effort the endpoint sends no `output_config.effort`: it requests adaptive thinking from a model that has it, and an older one, which thinks only within a budget, does not think. Summaries are requested unless the caller chooses `summary: none`. An explicit effort on an older model becomes a thinking budget and must leave room for it below the output limit (item 1); otherwise the endpoint returns `400 invalid_request_error` without calling the vendor. With no `reasoning` object, the endpoint adds no thinking settings. Explicit efforts follow section 4.3. Gemini thinks by default and needs no effort added.
11. **Messages to OpenAI Responses.** System instructions become `developer` messages, preserving their text and order. On models that support them, the provider adapter translates cache markers on input and tool results into Responses `prompt_cache_breakpoint` fields, subject to the target's limits. Anthropic's `cache_control` is not a Responses field. The endpoint does not retry a relay's refusal with different roles or cache markers.

---

## 6. A translated answer

1. **The inbound protocol's answer.** Streamed and whole answers have the inbound protocol's shape, with only the fields that protocol defines, each with a valid value. Nothing of Bifrost's appears, such as `extra_fields` or `is_bifrost_error`.
2. **Items any vendor accepts back.** A harness sends an answer's items back with the next request, which may go to OpenAI after a model switch, as the harness sent it. Every item of a Responses answer therefore has an id of OpenAI's form for its type, `msg_` for a message, `fc_` for a function call, `ctc_` for a custom tool call, `ws_` for a web search and `rs_` for reasoning, at most 64 characters and the same in every event of the stream, and a tool call keeps the vendor's `call_id`, without the thought signature Gemini adds to it, since OpenAI refuses a `call_id` longer than 64 characters. The signature goes instead into the `encrypted_content` of a reasoning item that immediately follows the call, has no summary, and has an id derived from the call's `call_id`. A reasoning item keeps its summary, which the harness shows, and carries no `content`; it carries `encrypted_content` only in an answer from a `gemini` provider, where it is Gemini's thought signature. Claude's reasoning state does not return through such an answer (section 9). OpenAI cannot take such an item back: with `store: false` it looks the item up by its id and fails. Its id therefore starts `rs_paddock_`, and the endpoint removes it from a request to an `openai` provider (675 §6.4 step 4).
3. **As translated.** The endpoint passes the translated answer on as it is otherwise. Gemini may end an answer with a part that holds only a thought signature; the translation carries it as a `redacted_thinking` block after the answer's text on Messages and as a reasoning item on Responses (item 2), which keeps the model's reasoning continuous, and the harness takes the answer's text from the text blocks.
4. **A refused prompt.** When a vendor refuses the prompt itself, as Gemini does with a `blockReason`, a Messages call fails with an `invalid_request_error` whose message gives the reason: a whole answer is a `400`, a streamed one ends with the error event. A Responses answer ends with `response.failed`, code `invalid_prompt`.
5. **The model.** The answer's `model` may be the vendor's version name. The harnesses accept it, and paddock does not use it.
6. **Usage** is where the inbound protocol puts it. In a Messages stream, `message_start` carries zeros and `message_delta` the counts.
7. **Reasoning as the vendor finished it.** A streamed reasoning item carries the state the vendor gave it when it was done, its summary and its encrypted reasoning, never an earlier one: OpenAI gives an item provisional encrypted reasoning when it adds the item and the final one when the item is done, and on Messages only the final one reaches the `redacted_thinking` block, so it goes back to OpenAI unchanged (section 5, item 7). On Responses, Claude's thinking and Gemini's thoughts are the item's summary, one summary part per thinking block or thought, streamed as OpenAI streams a summary: `reasoning_summary_part.added`, the text deltas, `reasoning_summary_text.done` and `reasoning_summary_part.done`, then `output_item.done` with the whole summary, which `response.completed` repeats.

---

## 7. Errors

1. **Status.** A vendor's status code is kept. The endpoint's own errors are as for any request: no provider offers the model, `models.use` refuses it, the translation fails, or a `previous_response_id` (section 5, item 3).
2. **Body.** The error body has the inbound protocol's standard shape: `{"type":"error","error":{"type","message"}}` for Messages, `{"error":{"message","type","code"}}` for Responses. `type` is the protocol's standard type for the status, such as `rate_limit_error` for `429` on Messages, and `message` is the vendor's own text. No key name, route or other detail of paddock's appears.
3. **Retry.** When the vendor says how long to wait, the answer carries `Retry-After`, in whole seconds rounded up, from the vendor's `Retry-After` header or from the `retryDelay` of a `google.rpc.RetryInfo` in Gemini's error body. When the vendor supplies no delay, the endpoint omits `Retry-After`. Errors while counting tokens also carry the no-retry signal defined in 675 §6.4. Codex retries a `429` only when it carries `Retry-After`.
4. **After the stream started**, the error ends the stream with the inbound protocol's error event.
5. **`401` and `403`** carry `X-Should-Retry: false` and set a project provider's status, as on a passthrough (264 §3.2).
6. **The session view.** The harnesses type these errors for the session view (262 §4.1): Claude Code by the error's type, Codex by its status code. Both are therefore right on a translated call.

### 7.1 Input too long on Messages to OpenAI Responses

Only the endpoint sees the vendor's structured refusal before translation discards its code. For `POST /v1/messages` to a deployment or project `openai` provider, the endpoint tells Claude Code when the same input cannot fit. This exception to items 1–4 rests on the vendor's code `context_length_exceeded` alone, in an error body, an `error` or `response.failed` stream event, or a whole answer that failed. Neither error text nor request size is evidence. Token counting, passthrough and other translations keep their own behavior.

- The Messages error keeps the vendor's message with a single `prompt is too long: ` prefix. The endpoint invents no token counts. Claude Code decides whether to compact and try again; the endpoint never trims or resends history.
- Before writing to the harness, the error is `400 invalid_request_error`, with any `Retry-After` of the vendor's, even if the vendor answered HTTP `200` and already sent `response.created`. Only a `502` stays `502 api_error`, and carries `X-Should-Retry: false` to prevent retrying the same input.
- Once the harness's stream has started, keep its status, headers and output and end it with one Messages `error` event, not a success event. The harness may not recover at this point.
- In either case record one failed call with the usage the vendor reported (section 8).

---

## 8. Usage

A translated call is recorded as any call is, one record per request (529 §2.1):

- `model` is the id the request named, never the vendor's version name;
- `mode` is empty (section 4.3);
- `usage` is the vendor's report, converted to paddock's `Usage`, where `inputTokens` leaves out cache reads and writes and `outputTokens` includes reasoning:

| `Usage`            | From OpenAI                    | From Gemini                                     | From Anthropic                |
| ------------------ | ------------------------------ | ----------------------------------------------- | ----------------------------- |
| `inputTokens`      | `input_tokens − cached_tokens` | `promptTokenCount − cachedContentTokenCount`    | `input_tokens`                |
| `cacheReadTokens`  | `cached_tokens`                | `cachedContentTokenCount`                       | `cache_read_input_tokens`     |
| `cacheWriteTokens` | The vendor's cache writes      | 0: Gemini reports none                          | `cache_creation_input_tokens` |
| `outputTokens`     | `output_tokens`                | `candidatesTokenCount + thoughtsTokenCount`     | `output_tokens`               |

A streamed call counts the usage the vendor last reported in its stream, once, however the stream ends: complete, ended early by the vendor, or cancelled by the harness. In particular, a Gemini in-stream error is a failed call even after HTTP 200. If the error carries no report, the endpoint takes the same request's last reported cumulative `usageMetadata` as partial usage (529 §2.1); without a report the usage is missing. A normal stop at the output limit is not a stream failure. Claude Code's `auto` mode classifier requests are ordinary calls of the session's model and are recorded. `count_tokens` is not recorded.

---

## 9. What differs on a translated call

**Assistant message phases.** An OpenAI Responses assistant message can carry a `phase` (`commentary` or `final_answer`). On Responses passthrough the endpoint leaves it as supplied, or absent, in both the answer and the items the harness sends back. On a Messages call to an `openai` provider:

- Messages has no standard field for the phase. The text of a `commentary` message is ordinary text just like that of a `final_answer`, never `thinking`. Whole and streamed answers keep the text in order with the tool calls. Several text parts of one item can arrive as one block or as separate blocks.
- The next request is translated in the order the harness sends, which can differ from the answer's. A text block in Messages history carries neither the Responses item id nor a stable block index. The response id identifies the whole answer and a tool's `call_id` pairs the call with its result, not with the surrounding text. Even identical histories can come from opposite phases. The endpoint cannot recover them and never guesses from the words, timing, position, tools or `stop_reason`.

| Difference                                                                                                                                                                                                                       | Harness and models                |
| -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | --------------------------------- |
| `auto` mode does not work: its server-side `safeguards` result exists only in Anthropic's API and is dropped in translation, and Claude Code blocks every action that needs the review when an answer carries none (`auto_mode_no_check_in_session`). paddock does not review tool calls in the endpoint (section 11); such a session runs in `bypass` or `workspace` | Claude Code with GPT and Gemini   |
| On its fallback metadata, Codex cuts tool output at 10 KB, chooses its own effort levels and context limit, and calls `apply_patch` through the shell, without the grammar that constrains a custom tool's input; a malformed patch fails and the model repairs it | Codex with Claude and Gemini      |
| Claude's reasoning state does not return through Codex's conversation (section 6, item 2): its thinking signatures are left out, so Claude's reasoning does not continue across tool calls                                                                                                                     | Codex with Claude                 |
| No hosted web search                                                                                                                                                                                                             | Codex with Gemini                 |
| Search citations arrive on a block already closed, which Claude Code tolerates, and their links are redirect addresses                                                                                                          | Claude Code with Gemini           |
| Gemini's signatures make tool call ids long, up to about 10 KB each; they count no tokens but make requests larger                                                                                                              | Claude Code with Gemini           |
| The model receives Claude Code's system prompt unchanged and calls itself Claude                                                                                                                                                 | Claude Code with GPT and Gemini   |
| A `system` message in mid-conversation becomes user content on Gemini; `context_management` has no effect and `stop_sequences` are dropped                                                                                    | Claude Code with GPT and Gemini   |
| The vendor cannot attribute calls to the harness's sessions, and sees Bifrost's user agent                                                                                                                                      | Every translated call             |
| Pi takes Gemini's `429` for spent quota, since its message speaks of quota and billing, and fails the turn without retrying, whatever `Retry-After` says                                                                         | Pi with Gemini                    |

---

## 10. Testing

### 10.1 Passthrough: byte replay

The byte-replay test of 675 §6.2 checks that a request of the provider's own protocol never enters translation, so Codex's `client_metadata` and session headers reach the vendor. On Responses passthrough, check the ids and phases of assistant messages in whole and streamed answers and in the items sent back as input, subject to the rewrite of 675 §6.4 step 4.

### 10.2 Translation: semantic conformance

A translated request is rebuilt, so it cannot be replayed byte for byte; it is checked for meaning instead, on every CI run, against fake vendors and without the network.

- **Fixtures**, recorded from real runs and redacted: the requests of the pinned Claude Code, Codex and Pi; the vendors' streamed answers, OpenAI's, Gemini's with a trailing signature-only part, and Anthropic's cut at `max_tokens`; and the vendors' error bodies, Gemini's `429` with `RetryInfo` among them.
- **Requests**, for each inbound protocol and each provider protocol: the model id; the messages' number, roles and order; the tools' names and schemas, where only `$schema` may be dropped; the system prompt without the billing header; effort as section 4.3 says; the output limit; `store: false`; no header or field private to the harness; no fast request; `400` for `previous_response_id`; reasoning state that goes back and forth, Gemini's signature from the tool call id, or from its reasoning item wherever the harness put it, back into the call's `thoughtSignature`, and none from an item whose call the request does not hold, and OpenAI's encrypted reasoning back into `encrypted_content`; of a Responses request's reasoning items, only Gemini's, and only to a `gemini` provider; thinking for a Responses request that names no effort; the namespace on a replayed call to a tool loaded by search, and on no other; and exactly the cache breakpoints of section 5, item 9 on a request to an `anthropic` provider, none on a request that marks its own.
- **Gemini effort**: both Messages and Responses fixtures check the final model URI and `generationConfig.thinkingConfig.thinkingLevel`, for whole answers and streams on both deployment and project instances. Without an explicit level, neither a summary preference nor adaptive thinking selects a level. The pinned encoder maps `none` on Helium to `low`, not to its `minimal` level; that fallback is not covered by the explicit-level guarantee.
- **Answers**: a valid event sequence of the inbound protocol, with deltas only to open blocks and every start matched by its stop, the citations of section 9 excepted; items that OpenAI accepts back, so a translated answer replays to its own vendor and to OpenAI; each of Gemini's signatures in a reasoning item, which goes back to Gemini on its call and reaches neither OpenAI nor Claude; a refused prompt as section 6, item 4 says; nothing of Bifrost's and no key id; text and tool arguments equal to the vendor's; and reasoning as section 6, item 7 says, summaries equal to the vendor's thinking, and the encrypted reasoning that goes back to OpenAI equal to the one of its finished item.
- **Message phases** (section 9): swap or omit only the phases in synthetic whole and streamed Responses answers. The Messages blocks and replayed history must not change apart from generated item ids. Check repeated text, multiple parts, and the order of text and tool calls together, including the ids that pair calls with results. Replay the actual blocks and a history in which the harness has reordered them.
- **Usage**: the recorded counts equal section 8's conversion.
- **Errors**: status, body shape, `Retry-After` from the vendor's header and from `RetryInfo`, and nothing internal. Check section 7.1 before and after the first downstream event, including the failed call's usage, and distinguish an ordinary `502` with the same text.

The release workflow runs `./scripts/e2e-fidelity.sh` without vendor credentials before the live matrix. This gate and the functional suite (`scripts/e2e-local.sh`) must both pass. `e2e/release-model.txt` selects one OpenAI model for the functional suite, including Claude Code's small model. All three external harnesses must report that model and record successful usage on that provider and model. Claude Code speaks Messages to the endpoint; Codex and Pi speak Responses. Native runs over Responses only when selected with `PADDOCK_E2E_HARNESS=native`. The live matrix has its own explicit rows.

### 10.3 The smoke matrix

Real vendors and the pinned harness CLIs, through paddock's own model endpoint. Automatic publication requires every automated case on every required row to pass. The release summary and `results.json` distinguish failed cases from **unverified** ones and identify each by row and case. Both block publication, even when other live calls succeed.

- **Rows**: Claude Code with Claude, GPT and two Gemini models; Codex with GPT, Claude and two Gemini models; Pi with Claude, GPT and a Gemini model. The rows of a harness's own protocol are the baseline. The release workflow clears local harness, row and case filters. Each case requires a successful live model call, one whose answer the vendor completed, except the injected `429` that Pi must not retry on Gemini (section 9). A run without a passing live call cannot verify the matrix.
- **Fidelity**, on every attempt of every case, never repeated: compare what the harness received with the vendor's answer, subject to the differences in section 9. Each vendor call is paired with the harness call it served, since the endpoint makes one vendor call per harness call, within that call and for the same model. A passthrough answer is the vendor's bytes. A translated answer carries the vendor's status and error text subject to section 6, item 4 and section 7.1, with the inbound protocol's error shape and standard type for the status and nothing internal (section 7); `Retry-After` as section 7, item 3 says; a stream's error or refused prompt; the text; the reasoning text, on Responses as the answer's final items hold it; the tool calls in number and order, each with the vendor's id, which on Messages may carry the suffix of section 5, item 7, its name and its arguments; every piece of the vendor's reasoning state, OpenAI's encrypted reasoning and Gemini's and Claude's signatures, in something the harness sends back, except where section 9 says it does not return; and the usage, as the inbound protocol states it. The vendor request keeps parallel tool calls on when the harness's does. Every call Gemini signed goes back to Gemini with its own signature, never the placeholder. paddock records the calls and tokens the vendors reported (section 8). Any difference fails the case.
- **Checks** of paddock's own, which fail the case independently of any vendor error: every turn completes; on Claude Code, `RunEnded.Text` is not empty; and the checks of the table below.
- **The model's part**: each case exercises a path only the model can take, such as several tool calls in one answer. An attempt in which the model does not take it is repeated, up to three attempts in all; when none takes it, the case fails, naming what the model did not do, since a translation that drops a switch, such as parallel tool calls, looks the same.
- **Availability**: only a turn ending `failed` with `model_unavailable` and a matching real call for that session and model with a structured overload or unavailable error (`503` or `529`) qualifies for a five-minute pause and one retry. Error prose, token counts, injected errors, the relay's own errors and unrelated responses do not qualify. The relay answers retries of the same model with its `503` or `529` for the rest of that attempt. If the same model is still unavailable after the pause, the case and later cases requiring that model are **unverified**, with the reason and relay call numbers. Other models continue, including the same vendor's. Independent failures, unknown errors, fidelity or usage differences, configuration and authentication errors fail the case without retry.
- **Effort**: the coding cases on Claude Sonnet with Claude Code and Pi set `low` between turns and verify the applied change and live value. The local functional suite checks the same setting on its configured model with the three external harnesses. An empty-history compact opens a fresh session on an unrecognized model id without a vendor key. The suite checks the precise refusal and empty live effort on Claude Code and Pi there.
- **Section 9**: the test declares, in one place, the differences of section 9 that change what it asserts: Pi with Gemini fails the turn on a `429`, and Claude's reasoning state does not return through Codex.

| Case                                                                         | Rows                                 | The model's part                                  | paddock's checks                                  |
| ---------------------------------------------------------------------------- | ------------------------------------ | ------------------------------------------------- | ------------------------------------------------- |
| Two turns of real coding: read files, change code, run tests; a commit on Claude Code | Every row                    | The tests pass after each turn; Claude Code commits; on Gemini, a call Gemini signed goes back | Codex with Claude reads at least 70 percent of the input from the cache (section 5, item 9) |
| Parallel tool calls                                                          | Every row                            | One answer holds several tool calls, and the reply the three files' words | Fidelity                                        |
| A subagent                                                                   | Claude Code and Codex                | It starts a subagent and replies with the subagent's word | The subagent's thread completes a turn          |
| An image                                                                     | Claude Code                          | It names the image's color                        | Fidelity                                          |
| An MCP tool with a complex JSON schema                                       | Claude Code                          |                                                   | No schema error                                   |
| Web search                                                                   | Claude Code and Codex                |                                                   | As section 5, item 5 says                         |
| An answer above 4,096 tokens                                                 | Codex with Claude                    | One answer holds more than 4,096 tokens, and the reply all its lines | Every vendor request allows more than 4,096 tokens (section 5, item 1) |
| Effort `high`                                                                | Codex with Claude                    | The reply is right                                | The vendor request asks for thinking (section 4.3) |
| A `429` in the vendor's format, Gemini's `RetryInfo` included                | Every translated row                 | The reply after the retry                         | The harness retries and the turn completes; Pi with Gemini fails the turn and shows the vendor's text (section 9) |
| A `400`                                                                      | Every translated row                 | The reply to the next turn                        | The session shows the vendor's text and nothing internal; the next turn completes |
| Compaction                                                                   | Every translated row                 |                                                   | The turn after it runs normally                   |
| A model switch: Claude to GPT and back, and to Gemini and back, on Claude Code; GPT to Claude and back, and to Gemini and back, on Codex; Claude to Gemini and back on Pi | The harnesses named | The file holds every step, and the reply after the switch back the codename and the step count | No vendor answers `400` |
| `auto` mode                                                                  | Translated rows of Codex             |                                                   | The task completes                                |

- **When**: before every release, as a gate of the release workflow, and on every Bifrost upgrade and every new version of a pinned harness. It spends real money, so it does not run on every pull request.
- **How**: `scripts/e2e-matrix.sh`, with `ANTHROPIC_API_KEY`, `OPENAI_API_KEY` and `GEMINI_API_KEY`, and each vendor's `*_BASE_URL` where it is not the official one, an origin as a provider's `base_url` is (675 §3.2). The release workflow sets them from the repository secrets `E2E_ANTHROPIC_API_KEY`, `E2E_OPENAI_API_KEY`, `E2E_GEMINI_API_KEY`, `E2E_ANTHROPIC_BASE_URL` and `E2E_OPENAI_BASE_URL`; a base URL secret that is not set leaves the official address. It installs the pinned harness CLIs, starts a `paddock server` with an `anthropic`, an `openai` and a `gemini` provider, and runs `TestCrossProtocolMatrix` and `TestCrossProtocolSwitch` of `e2e/` (build tag `e2e`, `PADDOCK_E2E_MATRIX=1`). The test process relays both legs of every call: the model endpoint's public URL and each provider's base URL point at the relay, so it records each harness's requests to the endpoint and the endpoint's requests to the vendor, and injects the vendors' `429` and `400`. The rows run one at a time, and each attempt of a case on its own agent. `PADDOCK_E2E_MATRIX_ROWS` and `PADDOCK_E2E_MATRIX_SWITCH_ROWS` (`harness@model`, `>` between the models of a switch) and `PADDOCK_E2E_MATRIX_CASES` pick a subset. The calls of each attempt, the paddock server's logs and `results.json`, a result per row and case with its attempts, go to `PADDOCK_E2E_MATRIX_OUT`; `TestCrossProtocolReplay`, with `PADDOCK_E2E_MATRIX_REPLAY` naming such a directory, judges the recorded calls again without the network, for fidelity and by the checks of the table that read only the calls. The MCP tool, web search, compaction and `auto` mode cases are run by hand.

### 10.4 Upgrading Bifrost

The model service owns Bifrost's process-wide capability resolver. Before starting any handler it binds one immutable catalog (675 §5.4); another startup in that process must agree, and cannot replace the binding. Only a Gemini provider key receives reasoning facts and the full vendor levels, including levels that config cannot express. Unknown facts and other protocols leave Bifrost's defaults intact. This requires exclusive ownership of the resolver, not per-request registration or isolation from other libraries.

The translation is Bifrost's, so it changes with Bifrost's version. paddock pins one, and upgrades it only when the byte replay, the semantic conformance tests and the smoke matrix all pass. Fixtures are recorded again when a harness or Bifrost changes what they hold. A fault of Bifrost's translation that is not one of the guarantees of sections 5 to 8 is fixed upstream, not worked around in the endpoint.

---

## 11. What is not covered

None of these conflicts with this design, and each can be added later:

- Falling back to another vendor on its own when one fails.
- Inbound Chat Completions and inbound Gemini requests: no harness sends either.
- Other kinds, such as Vertex AI or Bedrock.
- A switch to turn translation off per kind, harness, agent or project.
- Fast mode on a translated call.
- paddock's own version of the server-side safety review of Claude Code's `auto` mode.
- Inventing vendor-specific error codes. Section 7.1 recognizes `context_length_exceeded` only when the provider sends it.
- Vendor-side conversation state on a translated call (`previous_response_id`).
- The harness's own headers and `client_metadata` passed to another vendor, so that it attributes calls to the harness's sessions.
- A model catalog for Codex (`model_catalog_json`).
- The per-call fees of hosted tools, such as web search, in usage.
