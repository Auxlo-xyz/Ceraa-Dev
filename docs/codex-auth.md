# Codex authentication and the Codex provider

Ceraa can run inference on a ChatGPT subscription instead of an API key. There
is no Codex CLI and no local `codex` install involved; Ceraa speaks the same two
HTTPS protocols the Codex clients use: the device-auth flow for signing in, and
the Responses API on ChatGPT's backend for inference.

## User flow

1. `/codex-login` in Telegram, or the Codex button in the hub.
2. Ceraa replies with a verification URL and a short user code.
3. Open the URL, sign in to ChatGPT, and approve the code.
4. Ceraa polls, completes the exchange, and confirms the account is linked.

The flow expires after 15 minutes. `/codex-status` reports whether a credential
is currently stored and when the access token expires.

## Prerequisite

Device code authorization must be enabled for the account **before** the login
starts. In ChatGPT settings, open **Codex → Security → Enable device code
authorization for Codex**.

If this is off, approval fails and the only fix is the account setting. Ceraa
cannot detect it from the token endpoint, so it says so in the error hint.

## Protocol

This is not RFC 8628. The endpoints are account-scoped and the pending state
arrives as an error body, not a 428.

| Step | Request |
| --- | --- |
| Mint | `POST https://auth.openai.com/api/accounts/deviceauth/usercode` |
| Poll | `POST https://auth.openai.com/api/accounts/deviceauth/token` |
| Exchange | `POST https://auth.openai.com/oauth/token` |
| Verify in browser | `https://auth.openai.com/codex/device` |

The client id is `app_EMoamEEZ73f0CkXaXp7hrann` and the redirect URI is
`https://auth.openai.com/deviceauth/callback`.

Mint returns `device_auth_id`, `user_code`, `interval`, and `expires_at`. Note
that `interval` is a **string**, and `expires_at` carries microseconds with a
zone offset. Both are parsed tolerantly rather than by a single strict layout.

Poll responses:

- Pending: HTTP 403 (sometimes 404 or 429) with
  `error.deviceauth_authorization_pending`. Retry at the server's `interval`.
- Approved: `authorization_code` plus a `code_verifier` for PKCE.
- Terminal: `expired_token`, `access_denied`, or `code_already_used`. Do not
  retry; the user must start a new login.

## Token storage and refresh

| Secret name | Contents |
| --- | --- |
| `codex_access_token` | access token (JWT) |
| `codex_refresh_token` | refresh token |
| `codex_expires_at` | Unix expiry, seconds |

All three are encrypted with the store key in `~/.config/ceraa/secret.key`.
Access tokens are short lived; the refresh token is long lived and **rotates**,
so every refresh invalidates the previous one.

Refresh is serialised behind a mutex. Two concurrent refreshes would race, and
the loser would persist a token the server had already revoked, which looks
exactly like an invalid-credential bug. Refresh runs 5 minutes before expiry.

## Testing

The fake suite covers the whole protocol against an in-process OpenAI stub:
mint, repeated pending responses, approval, PKCE exchange, encrypted storage,
each terminal error, expiry, cancellation, and a rotated refresh.

```
go test ./internal/codexauth/
go test -race ./internal/codexauth/
```

A live probe exists for verifying a real account. It needs a human to approve a
code, and it writes real credentials, so it is skipped unless explicitly
enabled, and it refuses to run without `CERAA_HOME` set:

```
CERAA_LIVE_CODEX=1 CERAA_HOME=$HOME/.config/ceraa \
  go test ./internal/codexauth/ -run TestLiveCodexDeviceAuth -v -timeout 20m
```

It prints the URL and code, then reports token sizes and expiry. It never prints
token values. `CERAA_HOME` is mandatory on purpose: with an empty value the
store resolves relative to the package directory and drops a decryptable
credential into the working tree. `secret.key` and `secrets.json` are
gitignored for the same reason.

## The Codex provider

Signing in stores a credential; the **provider** is what actually routes
inference to it. Pick 🧠 Codex (ChatGPT) in the provider menu, or send
`/codex-login`.

Selection is deliberately not a model prompt. The endpoint is fixed, the
credential already exists in the store, and the model list is known, so there is
nothing to ask. If a credential is stored the provider activates immediately; if
not, the device login starts and the provider activates on approval, with no
second tap.

`/codex-status` distinguishes a stored credential from an active provider, because
those are different things: a token can be valid while Ceraa is still routing
somewhere else, and saying "authenticated" alone would imply a working setup that
does not exist.

A profile is a subscription route rather than an API key:

```json
{
  "url": "https://chatgpt.com/backend-api/codex",
  "model": "gpt-5.6-luna",
  "subscription": "codex"
}
```

The URL identifies the transport (`llm.UsesCodexNative`), and the token comes
from the encrypted store, never the profile.

### Inference endpoint

```
POST https://chatgpt.com/backend-api/codex/responses
[REDACTED_TEST_SECRET]<access token>
Content-Type: application/json
Accept: text/event-stream
```

The body is Responses API shaped, not chat completions. The system prompt is
lifted out of the message list into the separate `instructions` field.

### Constraints the endpoint enforces

Every one of these was established by probing the live endpoint. They are not
documented by OpenAI, and a copied client shape fails on them.

| Rule | Failure if ignored |
| --- | --- |
| `store` must be `false` | 400 `Store must be set to false` |
| `stream` must be `true` | 400 `Stream must be set to true` |
| `temperature` unsupported | 400 `Unsupported parameter: temperature` |
| `max_output_tokens` unsupported | 400 `Unsupported parameter: max_output_tokens` |
| `prompt_cache_options` unsupported | rejected |
| Unknown model ID | 404 `model_not_found`, or 400 not supported on ChatGPT accounts |

So the Codex transport never sends `max_output_tokens` or sampling parameters,
even though the rest of Ceraa's config carries them. A profile's
`max_output_tokens` is a local compaction budget only.

The endpoint answers with two different error envelopes, and both are parsed:
`{"detail": "..."}` for a rejected request shape, and
`{"error": {"message", "code"}}` for model and auth failures.

### Models

```
gpt-5.6-luna
gpt-5.6-terra
```

Only these were observed to work. This list is deliberately short and is **not**
copied from another client, whose list is stale in both directions: `gpt-5.5` is
retired (404) and `gpt-5.6-sol` / `gpt-6-sol` are refused on ChatGPT accounts
(400). `gpt-5.6-luna` is the free-tier model and the default.

An unrecognised ID is rejected by `llm.IsCodexModel` before a request is sent,
because the failure mode is an unconditional 400.

The context limit is not published by the endpoint. Ceraa uses a conservative
200000 as a compaction budget, which is a safety margin rather than a verified
figure.

### Streaming

Responses events map onto the same `ProviderResponse` contract as every other
transport, so no caller branches on provider:

| Event | Handling |
| --- | --- |
| `response.output_text.delta` | content delta |
| `response.reasoning_summary_text.delta` | reasoning delta |
| `response.output_item.added` / `.done` | `function_call` items, merged by output index |
| `response.completed` | usage, response id and model, finish reason |
| `error` | surfaced as a `ProviderError` |

The terminal event carries state only. Text and reasoning already arrived as
deltas, so repeating the accumulated value there would double it for any consumer
that concatenates every event.

Function calls arrive as whole items rather than argument deltas, so they are
collected and delivered once, with `finish_reason` `tool_calls`.

### Credential recovery

A request rejected as unauthorised triggers one forced token exchange and a
single replay, which recovers a credential revoked before its recorded expiry.
Refresh is serialised behind a mutex, because the refresh token rotates on every
use: two concurrent refreshes would leave the loser holding a token the server
had already revoked, which is indistinguishable from an invalid-credential bug.

## Testing

The fake suite covers the request shape against a stand-in endpoint: the
forbidden parameters are asserted absent, `store` and `stream` are asserted
present, both error envelopes are parsed, tool history is encoded in Responses
order, a duplicate tool result collapses, an unanswered tool call gets a
synthetic result, a 401 forces exactly one refresh and replay, and a request with
no credential is never sent.

```
go test ./harness/llm/ ./internal/codexauth/ ./internal/telegram/
go test -race ./harness/llm/
```

Two live probes exist, both skipped unless explicitly enabled, and both requiring
`CERAA_HOME`:

```
CERAA_LIVE_CODEX=1 CERAA_HOME=$HOME/.config/ceraa \
  go test ./internal/codexauth/ -run TestLiveCodexDeviceAuth -v -timeout 20m
```

```
CERAA_LIVE_CODEX=1 CERAA_HOME=$HOME/.config/ceraa \
  go test ./harness/llm/ -run TestLiveCodexAgentTurn -v -timeout 6m
```

The first completes a real device login. The second drives a full agent turn
through the real transport: a user request, a tool call, a tool result, and a
final answer that has to use the result.

`CERAA_HOME` is mandatory on purpose. With an empty value the store resolves
relative to the package directory and drops a decryptable credential into the
working tree. `secret.key` and `secrets.json` are gitignored for the same reason.
Neither probe prints token values.
