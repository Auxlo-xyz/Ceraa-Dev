# Codex WebSocket transport and `previous_response_id` continuation

Status: **dropped, not implemented.** `previous_response_id` was measured against
the live endpoint and is rejected outright on the SSE path, so the continuation
benefit has no partial version to salvage. Keeping SSE costs nothing that was
ever going to be kept. The design is recorded below for the record, and the
measured constraint that closed it is in "Measured constraint" further down.

## Measured constraint: `previous_response_id` is integral to WebSocket

This was an open question and is now answered, not inferred. Against the live
endpoint:

| request | result |
|---|---|
| ordinary SSE request | `200`, returns a `response.id` |
| same request plus `previous_response_id` in the body, `store: false` | `400` |
| `previous_response_id` set to a deliberately bogus id | `400`, `{"detail":"Unsupported parameter: previous_response_id"}` |

The field is not merely ignored on SSE, it is refused. The three facts fit
together:

1. `store: true` is rejected, so the endpoint stores no responses.
2. `previous_response_id` in the request body is rejected, so a request cannot
   point at a stored response.
3. Continuation therefore has no body-level representation at all. The only
   place it can live is connection-scoped state on a WebSocket.

This matches the reference implementation's structure: the delta body is built
only inside the WebSocket path, and its comment says continuation works "via
connection-scoped previous_response_id state". So dropping the WebSocket
transport drops delta continuation with it.

The SSE bandwidth win that survives without delta would have to come from
compressing the request body instead. That was measured as unnecessary for now
and is not part of this document.

## What this would have changed

Today every Codex request resends the whole conversation. At 23,270 input tokens
that is the entire prefix on the wire for each turn, and cache reuse is what
makes it affordable: the shipped configuration measures 81.6% aggregate without
the beta flag and 91.6% with it, over eight growing-prefix turns.

The Responses endpoint also accepts a WebSocket transport that keeps
conversation state on the connection. After the first turn, a request carries
only the newly appended suffix plus a `previous_response_id`, and the server
reconstructs the rest from connection-scoped state. The same eight turns would
send roughly 1-2k tokens per request instead of 3.4-14k.

## What it would not change

**Billed input tokens.** The server still processes the full context; it simply
already holds it. This is a bandwidth, latency and memory win, not primarily a
money win. Anyone expecting the bill to fall by 90% will be disappointed, and
that expectation should be corrected before this ships rather than after.

Given we already read 91.6% of the prefix from cache, the marginal *billing*
case is thin. The case for doing it is latency and bandwidth on long sessions,
plus immunity to the residual miss pattern - a delta request does not need the
cache to agree with itself.

## Protocol

Observed in `@earendil-works/pi-ai@0.87.1`,
`dist/api/openai-codex-responses.js`.

Endpoint: the same URL as SSE, scheme swapped, so
`wss://chatgpt.com/backend-api/codex/responses`.

Headers on the WebSocket differ from SSE in three ways that matter:

| header | SSE | WebSocket |
|---|---|---|
| `OpenAI-Beta` | `responses=experimental` | `responses_websockets=2026-02-06` |
| `session-id` | cache key | cache key (falls back to a fresh UUID when no key) |
| `x-client-request-id` | absent | same value as `session-id` |
| `accept`, `content-type` | set | deleted |

`Authorization: Bearer` and `chatgpt-account-id` are unchanged. Only one
`OpenAI-Beta` value can be present, so the two transports are mutually
exclusive and the value must be chosen per attempt.

Request frame: `{ "type": "response.create", ...body }`. The body is the same
Responses payload plus `previous_response_id` when continuing.

`store: false` is still mandatory. Continuation does not depend on server-side
storage; it depends on connection-scoped state, which is why the socket has to
stay open across turns.

## Delta computation

State kept per (session, account): the last request body and the response items
it produced.

```
baseline = [...lastRequestBody.input, ...lastResponseItems]
send     = previous_response_id = lastResponseId
           input               = currentInput[len(baseline):]
```

Only when `currentInput` begins with `baseline` **and** the rest of the body is
byte-identical to the last one. Otherwise the continuation is dropped and the
full input is sent. This guard is the whole safety story: a mismatch degrades to
today's behaviour rather than corrupting the conversation.

## Ceraa-specific risks

Ranked by how likely they are to bite.

1. **Tool-result truncation must be stable.** Ceraa truncates tool output at
   `MaxToolResultChars`. Under SSE that is recomputed identically every turn, so
   it is harmless. Under deltas, if a stored tool result is re-truncated
   differently the baseline comparison fails and every request falls back to
   full body - silently losing the entire benefit while looking healthy in the
   logs. Mitigation: freeze the truncation decision at write time, or measure
   and alert on the fallback rate.

2. **Overlapping requests in one session.** Two in-flight turns on one session
   would interleave and corrupt the continuation. If the Telegram bridge can run
   two turns for one session concurrently, the pool must be per-session and
   serialized. This must be confirmed against the coordinator before starting;
   it is the most likely source of a correctness bug.

3. **Ceraa does not currently retain response items.** Reasoning and tool-call
   items come back from the endpoint and are partly discarded. Reconstructing
   `lastResponseItems` needs those retained per session, which is new state and
   a new invalidation path (compaction, `/new`, session expiry).

4. **Reasoning replay.** The reference implementation requests
   `include: ["reasoning.encrypted_content"]` so reasoning items round-trip and
   can be replayed. Ceraa does not request it. Without it the baseline will not
   match on reasoning turns and those requests will fall back.

5. **Beta surface.** `responses_websockets=2026-02-06` is a dated preview flag
   against a preview endpoint. It can be withdrawn. The fallback must therefore
   be automatic and total, not a manual switch.

## Fallback ladder

In priority order, because the failure modes are not all recoverable:

1. `previous_response_not_found` - connection state was lost. Retry once on the
   same socket with the full body, dropping the continuation.
2. Connection limit reached before any stream event - retry once.
3. Transport failure **before** the stream starts - fall back to SSE for that
   session and stop attempting WebSocket.
4. Transport failure **after** the stream started - fail the turn. The response
   is partially consumed; silently retrying risks a duplicate tool call.

Every path must be visible in the log. A silent SSE fallback that reads as
"cache got worse" is how this would be misdiagnosed later.

## Proposed shape

- A `codexTransport` seam behind the existing `StreamingClient`, with SSE as the
  default and WebSocket opt-in by config, so this can ship dark and be enabled
  per install.
- A pool keyed by (cache key, account id), holding one idle socket with a bounded
  age and an idle timer, mirroring the reference implementation's shape. One
  socket per session, not one global socket.
- Continuation state held next to the session's message state, cleared on
  compaction and on any request whose body fails the byte-identity check.
- Metrics already exist in spirit: the cache trace lines should gain
  `delta=yes/no`, `prev_id=set/unset`, and `transport=ws/sse` so the fallback
  rate is observable from the existing log rather than a new subsystem.

## Sequencing

1. Land the transport seam with SSE preserved byte-for-byte. No behaviour change.
2. Land continuation state and delta computation, still on SSE's request
   *shape* is not possible - delta requires WebSocket. So instead: land the pool
   and instrumentation first, with full bodies still sent over WebSocket. That
   validates connection handling, headers and the fallback ladder in isolation
   from delta correctness.
3. Only then enable deltas, behind config, and watch the fallback rate.

Step 2 is the one worth doing even if delta is never enabled: a WebSocket
transport that sends full bodies still removes per-request connection setup, and
it exercises every failure path under real traffic.

## Questions this raised, now closed

- *Is the goal latency and bandwidth, or billed tokens?* Bandwidth. Billed
  tokens barely move, because the server processes the same context either way.
- *Can `previous_response_id` be had without WebSocket?* No. Measured, above.
  This is what decided the outcome: there is no half of this worth keeping.
- *Can two turns for one session be in flight at once?* Never answered, and now
  moot. It was the likeliest source of a real correctness bug.
- *Opt-in or default?* Moot.

## Why dropping it is not a loss

The SSE path with the session header and the beta flag reads 91.6% of the
prefix, up from roughly 22% before. That is the whole of the money available
here. The WebSocket work existed to cut bytes on the wire and to make cache
misses irrelevant, and neither was ever a billing win. So the cache problem this
started from is solved on the transport we kept, and the proposal that followed
it can go.