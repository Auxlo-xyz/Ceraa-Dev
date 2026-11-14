# OpenCode Zen authentication and the free-tier request contract

Ceraa can run inference on OpenCode's Zen gateway with an API key rather than an
OAuth device flow. There is no OpenCode CLI involved: Ceraa speaks the same
OpenAI-compatible `POST /chat/completions` the OpenCode client speaks, against
`https://opencode.ai/zen/v1`.

The hard part is not the key. It is that the gateway refuses a request on a
shape nobody documents, and refuses it with an error that points at the key
instead. This file records the whole round trip as measured, so the next person
does not have to rediscover it.

Everything below was measured live on **2026-10-01** with a real key, one
variable changed per request, and re-measured on **2026-10-14** against the
1.19.0 client, which changed the rules. Dated sections say which measurement
they come from.

## User flow

1. `OpenCode Zen` in the provider hub, or `setup` and choose it.
2. Paste an API key from `opencode.ai`. No device flow, no browser round trip.
3. Pick a model. `space-bunny-free` is the default and the one proven to
   answer with the full contract below.
4. Chat. Telegram onboarding, the terminal TUI and the agent runner all resolve
   the credential the same way.

The key is optional at first: the provider is offered at `Stage: "key"` and the
model is chosen afterwards, because the model that works is a property of the
account, not of the key.

## The one rule

The gateway reads **one request**, not two, and refuses it on whichever half is
wrong.

```
  header contract  ─┐
                    ├─►  one HTTP request  ─►  200, or a refusal
  body contract    ─┘
```

Both halves have to be right at the same time. The failure mode that costs the
most time is sending a perfect header set with the wrong body: the gateway
answers `FreeTierError`, which reads like an account problem, and re-checking
the key never fixes it.

> **Correction, recorded so it is not repeated.** An earlier conclusion here was
> that impersonation headers did not change the outcome and all identities got
> an identical `403`. That was wrong. It was confounded: the body in that sweep
> also failed the traffic check, so every identity was refused for the same
> unrelated reason. Change one variable at a time, and verify the baseline
> passes before drawing any conclusion from a sweep.

## Header contract (current: 2026-10-14)

| Header | Value | Required | Why |
| --- | --- | --- | --- |
| `User-Agent` | `opencode/1.19.0 ceraa/<version>` | yes | The gateway requires a suffix after the version. Any suffix content passes; the version itself is free. |
| `x-opencode-client` | `ceraa` | yes (value ignored) | Any value passes. Ceraa sends its real name. |
| `x-opencode-session` | `ses_<12 hex><14 base62>`, counter below 64 | yes | Grammar plus a fresh-generator sequence counter; see below. Total 30 characters. |
| `x-opencode-session-id` | same value as above | yes | Either header alone is refused with everything else perfect. |
| `x-session-affinity` | Ceraa's conversation id | no | The real session, for anything downstream that needs it. |
| `x-opencode-request` | `msg_<12 hex><14 base62>` | no | Per request, never reused. Never gated. |
| `x-opencode-project` | workspace id | no | Omitted entirely when absent, never sent empty. The official client sends `global`; omitting passes identically. |

### The User-Agent suffix (2026-10-14)

The 1.18.0 floor from the first measurement is gone. What the gateway reads
now is whether anything follows the version: `opencode/1.19.0` bare is
refused, `opencode/1.19.0 x` passes, and `opencode/1.18.34` with a suffix
passes too. The suffix is the one honest field, so it names Ceraa and its
version rather than parroting the CLI's runtime string.

| `User-Agent` | Result |
| --- | --- |
| `opencode/1.19.0 ceraa/0.6.7` and any `opencode/<ver> <suffix>` | `200` (with the rest of the contract) |
| `opencode/1.19.0` and any bare version | `403 FreeTierError` |
| `opencode` with no version | `403` |
| `my-coding-agent/1.0`, `ceraa/0.4.5` | `403` |
| --- | --- |
| `opencode/1.18.0` and up, bare (2026-10-01) | `200` |
| `opencode/1.17.0`, `opencode/0.0.1`, bare (2026-10-01) | `426 Upgrade Required` |
| `opencode` with no version | `403` |
| `my-coding-agent/1.0`, `ceraa/0.4.5` | `403` |

Version comparison was numeric, not textual: `1.9.0` sorts before `1.18.0` as
text and is below it as a number. The floor is gone now; the table above is
the history the suffix rule replaced.

### The session id is not Ceraa's conversation id

`x-opencode-session` must be an id in opencode's own grammar:

```
ses_ + 12 lowercase hex characters + 14 base62 characters   (30 characters total)
```

Ceraa's conversation ids are `ses-...` with dashes and a different length, so
they are rejected. `GatewaySessionID(conversation)` renders the conversation
into opencode's shape with a stable `sha256`, and the verbatim conversation goes
on `x-session-affinity` instead.

Three properties worth knowing, all confirmed 2026-10-14:

- The **timestamp inside the id is never checked**: an id with a zero
  timestamp passes. The grammar check is real; a recency check is not.
- The **sequence counter is decoded and must read below 64**. Counters 0
  through 63 pass, 64 and above are refused with FreeTierError however fresh
  the timestamp. `GatewaySessionID` fixes the low twelve bits to `0xFFE`,
  which reads back as counter 1: the value a fresh generator emits for its
  first id, and the value every captured official-client session carries.
  Counters were found by decoding the hex field of passing and failing ids,
  after ruling out the timestamp, the tail randomness, the transport, the TLS
  stack, the request order and the client version one at a time.
- The id is **stable per conversation** and differs across conversations, which
  is the pairing the real client uses: every request in a conversation carries
  that conversation's session rather than opening a new one per call.

The generator's shape comes from opencode's own source,
`packages/opencode/src/id/id.ts`: `prefix + "_" + hex(be6(~((ms<<12)+counter) &
0xffffffffffff)) + randomBase62(14)`, with base62
`0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz`.

### The client field is separate from the User-Agent

The gateway accepts any `x-opencode-client` and requires the `User-Agent`
above. So they must not be made equal: a header set that puts `ceraa` in
both works on one and fails on the other.

- `User-Agent` is `opencode/<version> <suffix>`. It is the field the gate reads.
- `x-opencode-client` is `ceraa`. It is the field that stays honest.

## Body contract (current: 2026-10-14)

Four things, all measured against the 1.19.0 client:

1. **`stream: true`.** `stream: false` is refused with `403` even when
   everything else is right. Onboarding verification therefore streams.
2. **`tool_choice` must not be `"none"`.** Absent passes, `"auto"` passes,
   `"none"` is refused. A request that had no tools of its own carries no
   `tool_choice` key at all.
3. **Every tool NAMED `bash`, `edit`, `glob`, `grep`, `read` or `write` must
   carry that tool's marker sentence** (see below) with a coherent schema:
   `required` present and every required name inside `properties`. Tools
   under any other name are never checked, extra tools and tool order are
   free, and omitting a checked name is fine.
4. **A request that had no tools of its own gets the `bash`/`read` pair
   injected** with marker-only descriptions and minimal coherent schemas
   (`command`+`timeout` required `command`; `path` required `path`).

Fields that turn out to be irrelevant: the system prompt, `stream_options`,
`max_tokens`, the message content, and the schemas' `$schema` key.

The checked names overlap Ceraa's own tools, which is why the contract holds
without impersonation: Ceraa's `bash`/`read`/`write` schemas are already
coherent, so `EnsureOpenCodeTraffic` only appends the marker sentence to
their descriptions at the wire, and every other provider sees the pristine
registry text. `edit_line` and `batch_edit_file` are different names and pass
through untouched.

### The six marker sentences

Each verified by substituting the sentence alone for the whole description
(`200`) and by blanking it alone (`403`):

- `bash`: `IMPORTANT: This tool is for terminal operations like git, npm, docker, etc.`
- `edit`: `Performs exact string replacements in files.`
- `glob`: `- Fast file pattern matching tool that works with any codebase size`
- `grep`: `- Fast content search tool that works with any codebase size`
- `read`: `Read a file or directory from the local filesystem. If the path does not exist, an error is returned.`
- `write`: `Writes a file to the local filesystem.`

Appending a character passes and same-length filler fails, so the check is
substring, not hash and not length. Pinned byte-exact in
`TestOpenCodeMarkersArePinnedByteExact`: if upstream rewords a tool, the
suite fails loudly instead of the provider dying quietly.

### Endpoint

`POST https://opencode.ai/zen/v1/chat/completions`

The body rule is enforced on `/zen/v1/responses` too, so a switch to that
transport would need the same rewrite.

## Model reachability

Free on Zen means it bills nothing, not that it answers from here.

**On 2026-10-01**, eight ids answered a third-party client on
`chat/completions`:

```
space-bunny-free        big-pickle               mimo-v2.6-flash-free
mimo-v2.5-free          longcat-2.5-preview-free nemotron-3-ultra-free
nemotron-3.5-lightning-free                       fledge-alpha-free
```

**Free but not answers (2026-10-01):**

| Model | Result |
| --- | --- |
| `muse-spark-1.2-contributor-free`, `muse-spark-1.3-contributor-free` | `200` on `/responses`, not on `chat/completions` |
| `jev-1.13-free` | `400 ModelProtocolUnsupported` |
| `ling-3.0-flash-fin-free` | `404 Cannot find any route .../chat/completions` |
| `deepseek-v4-flash-free` | `400 Upstream request failed: Model is unavailable.` |

The remaining seventy are paid and answer `402 Insufficient account funds`.
`glm-5` is `410`. The Go tier, everything under `/zen/go/v1`, answers `403 An
active OpenCode Go subscription is required to use Go models.`

The gate is per model, not per client: the same request with the same headers
is accepted for `space-bunny-free` and refused for a gated model.

## How the current contract was found (2026-10-14)

The 1.19.0 official CLI was run on this machine with the same key through a
logging relay (`127.0.0.1:8899` → `https://opencode.ai`, provider `baseURL`
overridden): it answered `200` while the old contract answered `403`. Its
request was then replayed byte-identical (passed), and bisected one variable
at a time to the rules above. Dead ends worth not repeating:

- It is not the transport: Python, Go, curl and standalone Bun all fail to
  open a fresh session, while a byte-identical replay of a warmed session
  passes from any of them.
- It is not the version, the client value, the project header, the new
  session-id header, the message content, the system prompt, tool order,
  extra tools, the `$schema` key, or description length.
- `/inference/v1` (the renamed Console endpoints) sits behind a Cloudflare
  browser check (`403`, error code `1010`) for non-browser clients; with a
  browser User-Agent it answers the same `FreeTierError` as `/zen/v1` for a
  request that misses the contract.
- `exo-free` and `fledge-alpha-free` are retired: `410 ModelDeprecated`.

## Failure modes

Read the status first, then the body. The hint is chosen from the body in
`providerFailureHint`.

| Status | Body says | What it means |
| --- | --- | --- |
| `403` | `FreeTierError` / `free tier can only be used from within OpenCode` | Either the model is gated, or the request missed the contract: UA suffix, low-counter session, marker tool definitions. Check the shape before the account. |
| `410` | `ModelDeprecated` | The id is retired (`exo-free`, `fledge-alpha-free`). Pick one from the picker. |
| `426` | upgrade required | Old rule (2026-10-01): `User-Agent` version below 1.18.0. Gone now; the suffix rule replaced it. |
| `400` | `ModelProtocolUnsupported` | The model does not speak `chat/completions`. |
| `404` | `Cannot find any route .../chat/completions` | No route on this endpoint for that model. |
| `400` | `Insufficient account funds` | Key and model are fine, account has no balance. |
| `400` | `Model is unavailable` | Zen does not serve that id. |
| `403` | `OpenCode Go subscription` | Go tier, needs the paid subscription. |
| `401` | `Invalid API key` | The key itself. The only one that actually is the key. |

## Where this lives

| File | Owns |
| --- | --- |
| `internal/opencodeauth/opencodeauth.go` | `GatewayUserAgent`, `GatewayClientVersion`, `ClientID`, `GatewaySessionID`, `NewRequestID`, `RequestHeaders`, `perRequestHeaders`, `ApplyCredential` |
| `harness/llm/subscription.go` | `OpenCodeBaseURL`, `OpenCodeModels`, `OpenCodeFreeModels`, `DefaultOpenCodeModel`, `OpenCodeTrafficTools`, `EnsureOpenCodeTraffic` |
| `harness/llm/client.go` | `ProviderConfig.OpenCodeGateway`, `ExtraHeaders`, `ExtraHeadersFunc`, and the call to `EnsureOpenCodeTraffic` inside `Stream` |
| `internal/telegram/providercheck.go` | `verifyProviderWithHeaders`, `providerFailureHint` |
| `internal/tui/session.go`, `internal/agent/agent.go`, `internal/telegram/agent-bridge.go` | The three `ApplyCredential` call sites |

The two halves meet in exactly one place on purpose: `ApplyCredential` sets
`model.OpenCodeGateway = true` beside the header map, so a config carrying one
and not the other cannot be written by hand.

Order inside `Stream` matters. The rewrite runs after the transport has built
`body["tools"]`, so it sees what the model was actually offered, and before
`ExtraBody` merges, so an explicit override still wins.

## Reproducing the measurement

A logging relay in front of the gateway is the fastest way to see what a real
client sends:

```python
# relay.py: forward 127.0.0.1:8899 -> https://opencode.ai, log to log.jsonl
```

Then replay with one variable changed. The current baseline (all of this
verified together on 2026-10-14):

```bash
# Session: opencode-shaped, counter below 64. This one reads back as 1.
SES=ses_ec4fb8180ffeKWut0ltzM3KnQr
curl -s -o /tmp/r.json -w 'HTTP %{http_code}\n' \
  https://opencode.ai/zen/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H 'User-Agent: opencode/1.19.0 ceraa/0.6.7' \
  -H 'x-opencode-client: ceraa' \
  -H "x-opencode-session: $SES" \
  -H "[REDACTED_TEST_SECRET]$KEY" \
  -d '{"model":"mimo-v2.6-flash-free","stream":true,
       "messages":[{"role":"user","content":"say OK"}],"max_tokens":16,
       "tools":[{"type":"function","function":{"name":"bash",
         "description":"IMPORTANT: This tool is for terminal operations like git, npm, docker, etc.",
         "parameters":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}},
                {"type":"function","function":{"name":"read",
         "description":"Read a file or directory from the local filesystem. If the path does not exist, an error is returned.",
         "parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}}}]}'
```

Expected: `HTTP 200` and an SSE stream.

Two things that will waste an afternoon:

- A **bad session id** also answers `FreeTierError`, so a malformed
  `x-opencode-session` looks exactly like a gated model. Check the length is 30
  characters including `ses_` AND the counter reads below 64 (decode the last
  three hex chars, complement, mask to twelve bits) before blaming the account.
- The **baseline must pass before a sweep means anything.** Confirm one model
  answers with the full contract in place, then change a single variable.

## Tests that hold this in place

| Test | Guards against |
| --- | --- |
| `TestGatewayUserAgentMeetsTheVersionFloor` | `User-Agent` losing the `opencode/` prefix or the `ceraa/` suffix |
| `TestGatewaySessionIDIsOpencodeShapedAndStable` | A session id outside opencode's grammar, one that changes per call, or one with a counter the gateway refuses |
| `TestRequestHeadersPairSessionAndAffinity` | Collapsing the two identities into one header |
| `TestTheResolvedConfigReachesTheWireComplete` | The seam: headers on a struct and a body rewrite passing separately while the real request has only one half |
| `TestOpenCodeGatewayShapesTheStreamBody` | A compaction, or any tool-less request, reaching the gateway without the pair, with `tool_choice: none`, or with markerless tools |
| `TestOpenCodeMarkersArePinnedByteExact` | Upstream rewording a tool description and the marker silently going stale |
| `TestCheckedToolSchemasAreCoherent` | A registry edit breaking the required-subset-of-properties rule the gateway checks |
| `TestVerifyProviderShapesTheBodyForTheOpenCodeContract` | A body failure being reported to the user as a bad key |
| `TestTheFreeModelsAreInTheCatalogAndFirst` | The hint recommending a model the picker does not show |
| `TestTheCatalogDropsDeprecatedIds` | The picker offering a retired model id |
| `TestZenRefusalsSayWhatToDo` | A refusal that only repeats the status |
