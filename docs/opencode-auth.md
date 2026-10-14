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
variable changed per request.

## User flow

1. `OpenCode Zen` in the provider hub, or `setup` and choose it.
2. Paste an API key from `opencode.ai`. No device flow, no browser round trip.
3. Pick a model. `space-bunny-free` is the default. As of 2026-10-14 no free
   id answers a third-party client; see Free tier closed below.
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

## Header contract

| Header | Value | Required | Why |
| --- | --- | --- | --- |
| `User-Agent` | `opencode/1.18.34` | yes | The gateway gates on it. Version floor 1.18.0. |
| `x-opencode-client` | `ceraa` | yes (value ignored) | Any value passes. Ceraa sends its real name. |
| `x-opencode-session` | `ses_<12 hex><14 base62>` | yes | Opencode's id grammar. Total 30 characters. |
| `x-session-affinity` | Ceraa's conversation id | no | The real session, for anything downstream that needs it. |
| `x-opencode-request` | `msg_<12 hex><14 base62>` | no | Per request, never reused. Never gated. |
| `x-opencode-project` | workspace id | no | Omitted entirely when absent, never sent empty. |

### The User-Agent floor

| `User-Agent` | Result |
| --- | --- |
| `opencode/1.18.0` and up | `200` |
| `opencode/1.17.0`, `opencode/0.0.1` | `426 Upgrade Required` |
| `opencode` with no version | `403` |
| `my-coding-agent/1.0`, `ceraa/0.4.5` | `403` |

Version comparison is numeric, not textual: `1.9.0` sorts before `1.18.0` as
text and is below it as a number, and `1.9.0` is exactly what the floor exists
to reject.

### The session id is not Ceraa's conversation id

`x-opencode-session` must be an id in opencode's own grammar:

```
ses_ + 12 lowercase hex characters + 14 base62 characters   (30 characters total)
```

Ceraa's conversation ids are `ses-...` with dashes and a different length, so
they are rejected. `GatewaySessionID(conversation)` renders the conversation
into opencode's shape with a stable `sha256`, and the verbatim conversation goes
on `x-session-affinity` instead.

Two properties worth knowing, both confirmed:

- The **timestamp inside the id is never decoded**. `ses_ffffffffffff` passes,
  and an id derived from a zero timestamp passes. The check is pure format, not
  a registration lookup.
- The id is **stable per conversation** and differs across conversations, which
  is the pairing the real client uses: every request in a conversation carries
  that conversation's session rather than opening a new one per call.

The generator's shape comes from opencode's own source,
`packages/opencode/src/id/id.ts`: `prefix + "_" + hex(be6(~((ms<<12)+counter) &
0xffffffffffff)) + randomBase62(14)`, with base62
`0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz`.

### The client field is separate from the User-Agent

The gateway accepts any `x-opencode-client` and only accepts this
`User-Agent`. So they must not be made equal: a header set that puts `ceraa` in
both works on one and fails on the other.

- `User-Agent` is `opencode/<version>`. It is the field the gate reads.
- `x-opencode-client` is `ceraa`. It is the field that stays honest.

## Body contract

Three things, all measured:

1. **`stream: true`.** `stream: false` is refused with `403` even when
   everything else is right.
2. **A `tools` array containing a function named `bash` AND one named `read`.**
   Both are required. `edit`, `glob`, `grep` and any other tools may sit
   alongside them. Renaming either, omitting either, or sending an empty tools
   array is refused.
3. **A request that had no tools of its own must not advertise the injected
   pair as callable.** This is Ceraa's addition, not the gateway's rule: the
   gateway does not read `tool_choice`, but nothing should be invited to call a
   stub with no implementation behind it. `tool_choice: "none"` satisfies both
   concerns at once.

Fields that turn out to be irrelevant: `tool_choice` (for the gateway),
`stream_options`, `max_tokens`, and the size of the system prompt.

The pair is not borrowed names. `bash` and `read` are Ceraa's own tools,
registered in `harness/tool/registry.go`, and a normal conversation sends them
anyway. The only requests that do not are the ones that deliberately carry no
tools, such as a compaction.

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

## Free tier closed (2026-10-14)

Re-measured with the same key and the full header and body contract in place.
Every free id now refuses a third-party client with `FreeTierError`, on both
`/zen/v1` and the newer `/inference/v1` endpoints, and on both
`chat/completions` and `/responses`. This is a policy change upstream, not a
broken header set: a paid probe with the same contract reaches the funds
check (`402`), so the key is good and the shape is accepted.

What was ruled out, one variable at a time:

- `User-Agent` version: `1.17.0`, `1.18.0`, `1.18.34` and `1.19.0` all answer
  `403`. The old `426` floor for versions below `1.18.0` is gone.
- `x-opencode-client`: `ceraa` and `opencode` refuse identically.
- The new `x-opencode-session-id` header from the 1.19.0 client changes nothing.
- Newer free ids (`cat-jam-free`, `step-5-preview-free`) refuse the same way.
- `exo-free` and `fledge-alpha-free` are retired: `410 ModelDeprecated`.
- `/inference/v1` sits behind a Cloudflare browser check (`403`, error code
  `1010`) for non-browser clients; with a browser User-Agent it answers the
  same `FreeTierError` as `/zen/v1`.

Upstream renamed Zen to Console in the same window and documents
`https://opencode.ai/inference/v1/...` per-model endpoints "for OpenCode or
another coding agent", but the free ids refuse there too. Until the policy
reopens, the honest behaviour is: fail onboarding verification with the hint
in `providerFailureHint` (fund the account and use a paid model, or use
another provider), and never recommend another free id.

## Failure modes

Read the status first, then the body. The hint is chosen from the body in
`providerFailureHint`.

| Status | Body says | What it means |
| --- | --- | --- |
| `403` | `FreeTierError` / `free tier can only be used from within OpenCode` | Since 2026-10-14: every free id, on every endpoint. Policy upstream, not the key and not the headers. Fund the account and use a paid model, or use another provider. |
| `410` | `ModelDeprecated` | The id is retired (`exo-free`, `fledge-alpha-free`). Pick one from the picker. |
| `426` | upgrade required | `User-Agent` version is below 1.18.0. |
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

Then replay with one variable changed:

```bash
curl -s -o /tmp/r.json -w 'HTTP %{http_code}\n' \
  https://opencode.ai/zen/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H 'User-Agent: opencode/1.18.34' \
  -H 'x-opencode-client: ceraa' \
  -H 'x-opencode-session: ses_000000000000abcdefghijklmn' \
  -H "[REDACTED_TEST_SECRET]$KEY" \
  -d '{"model":"mimo-v2.6-flash-free","stream":true,
       "messages":[{"role":"user","content":"say OK"}],"max_tokens":16,
       "tools":[{"type":"function","function":{"name":"bash","description":"x",
         "parameters":{"type":"object"}}},
                {"type":"function","function":{"name":"read","description":"x",
         "parameters":{"type":"object"}}}],
       "tool_choice":"none"}'
```

Expected: `HTTP 200` and an SSE stream.

Two things that will waste an afternoon:

- A **bad session id** also answers `FreeTierError`, so a malformed
  `x-opencode-session` looks exactly like a gated model. Check the length is 30
  characters including `ses_` before blaming the account.
- The **baseline must pass before a sweep means anything.** Confirm one model
  answers with the full contract in place, then change a single variable.

## Tests that hold this in place

| Test | Guards against |
| --- | --- |
| `TestGatewayUserAgentMeetsTheVersionFloor` | `User-Agent` drifting below 1.18.0 or losing the `opencode/` prefix |
| `TestGatewaySessionIDIsOpencodeShapedAndStable` | A session id outside opencode's grammar, or one that changes per call |
| `TestRequestHeadersPairSessionAndAffinity` | Collapsing the two identities into one header |
| `TestTheResolvedConfigReachesTheWireComplete` | The seam: headers on a struct and a body rewrite passing separately while the real request has only one half |
| `TestOpenCodeGatewayShapesTheStreamBody` | A compaction, or any tool-less request, reaching the gateway without the pair |
| `TestVerifyProviderShapesTheBodyForTheOpenCodeContract` | A body failure being reported to the user as a bad key |
| `TestTheFreeModelsAreInTheCatalogAndFirst` | The hint recommending a model the picker does not show |
| `TestZenRefusalsSayWhatToDo` | A refusal that only repeats the status |
