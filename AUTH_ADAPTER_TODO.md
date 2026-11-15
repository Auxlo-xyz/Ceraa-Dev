# Provider Auth Adapter TODO

## Hermes

- [x] Read Hermes `auth.json` without copying credentials into Ceraa.
- [x] Resolve API-key pool entries and provider state entries.
- [x] Normalize common Hermes provider aliases.
- [x] Refresh expiring credentials through native HTTP token endpoints.
- [x] Remove the runtime dependency on the Hermes CLI.
- [x] Add a Telegram onboarding option for Hermes-backed chat providers.
- [x] Add Ceraa-native Nous Portal device login with encrypted credential storage.
- [x] Keep credentials in memory only.
- [x] Add native Responses API transport for `openai-codex`.
- [x] Add native Anthropic Messages transport for `minimax-oauth`.
- [ ] Add Hermes profile selection when multiple Hermes providers are configured.
- [ ] Add explicit Hermes credential status and rotation commands in Ceraa.

## Freebuff (removed)

Freebuff was investigated and then removed. It is a hosted, ad-funded service
whose free mode is closed to API clients: the completions route answers
`403 free_mode_cli_required` with "Calling the API directly is not supported and
may get your account banned", and the published CLI is a TUI with no headless
mode, so there is no supported way to drive it from another agent.

What was learned and is worth keeping, in case the question comes up again:

- Auth is a device-code login against `freebuff.com/api/auth/cli/code` plus a
  `GET /api/auth/cli/status` poll. `expiresAt` comes back as epoch-millis in a
  JSON number despite the TypeScript types declaring a string, and it must be
  echoed byte-for-byte.
- Quota is granted per hosted session, not per token: `GET /api/v1/freebuff/session`
  to probe, `POST /api/v1/freebuff/session/admission` to claim, and the session
  is re-admitted on the same instance id when it lapses.
- The hosted API host is `https://www.codebuff.com`. The bare `codebuff.com`
  host 301s to it, and Go strips `Authorization` on a cross-host redirect, so
  using the bare host makes every authenticated call look like a revoked token.
- `codebuff_metadata` is a top-level body field, and `run_id` must be a run
  registered first via `POST /api/v1/agent-runs`; an invented one fails with
  400 "runId Not Found".
- Account entitlements are region-tiered. A limited-tier account gets a smaller
  daily Freebucks pool, a short model list with per-model session-hour caps,
  and none of the zero-priced models.

The client gate keys on signals a client chooses, and defeating it would mean
forging their canonical system prompt against an explicit ban warning. That is
not a trade Ceraa makes.
