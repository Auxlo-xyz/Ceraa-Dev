# IMPLEMENTATION.md — Ceraa Extraction from Soraacode

> Source analysis: `/workspace/soraacode` (Bun 1.3 + Effect, 400+ TS files, `agent/core`, `agent/llm`, `agent/soraacode`, `telegram-bridge`) vs `/workspace/ceraa` (Go 1.27 single binary).

## 1. Overview

Soraacode is a full Effect-based headless agent with SSE server, Drizzle SQLite, 12 tools, 8 LLM protocols, plugin/MCP/LSP/PTY, scheduled tasks, compaction/revert. Ceraa is minimal async harness with 6 tools, JSON sessionstore, OpenAI-only streaming, raw net/http Telegram poll.

Gap is largest in bridge sync: soraacode bridge is 120+ compiled modules vs Ceraa `internal/telegram` 8 files. Harness, session, LLM, config are all richer in soraacode.

## 2. Telegram Bridge — How Sync Works

### 2.1 Runtime

- `telegram-bridge/dist/index.js` entry, `cli.js` daemon with PID/statefile, `config.js` builds `TELEGRAM_BOT_TOKEN`, `ALLOWED_USER_ID`, `SORAACODE_API_URL` (127.0.0.1:4097), `MESSAGE_MERGE_WINDOW_MS=1500`, `BASH_TOOL_DISPLAY_MAX_LENGTH=128`, `TRACK_BACKGROUND_SESSIONS`.
- `runtime/bootstrap.js` wizard from `.env.example`, `runtime/paths.js` `appHome/logFile`, `service/manager.js` daemon start/stop.
- `package.json` `soraacode-telegram@0.25.0` with `grammY@1.45`, `@grammyjs/menu`, `@soraacode/sdk@1.18`, `better-sqlite3`, `ws`.

Ceraa equiv: `internal/telegram/bot.go` long-poll `getUpdates?timeout=30`, `internal/config/config.go` env overrides, `signal.NotifyContext` graceful shutdown, `ceraa stop` plus a PID file recording `start_ticks` for pid-reuse safety. No wizard, no proxy support.

**Supervision.** There is no init system on this host: PID 1 is `bun`, systemd is
offline and cron is absent, so nothing restarts the bot and a crash stays a crash.
`scripts/ceraa-supervisor.sh {start|stop|watch}` fills that gap. It is tracked,
every path is overridable by environment variable, and `watch` takes an `flock`
so only one watcher can run — two were running concurrently and double-logged
every restart. `start` is safe to repeat: the pid file is the lock and `ceraa
start` refuses a second instance.

The launcher it invokes (`run_ceraa.sh`, outside the repo) supplies
`TELEGRAM_BOT_TOKEN` and is deliberately untracked.

Liveness must not be tested with `kill -0`, which succeeds on a zombie, and
PID 1 never reaps one — so a killed bot stays in the process table looking
healthy forever. The supervisor rejects `Z` state explicitly. Equally, do not use
`pgrep -f ceraa` to count instances: the pattern matches the shell running the
grep, which reports a healthy bot as a duplicate and invites killing the wrong
process. Use the PID file.

A rebuild does not reach the bot. There is no reload, and the supervisor only
notices a process that has died, so a running bot keeps serving the binary it
started with while `bin/ceraa` is rewritten underneath it. The check is the two
timestamps against each other: `ps -o lstart= -p <pid>` for when the process
started, and the mtime on `bin/ceraa`. A binary newer than the process means
every fix since is unshipped and the only evidence of that is a fix appearing to
do nothing. This happened once: a correctly tested and committed fix was live in
`bin/ceraa` and absent from the bot, and the only reason it was caught is that
the start time was read before assuming the restart had happened.

`HOME` is `/workspace` and `CERAA_HOME` is `/workspace/.config/ceraa`, both
inherited from the launcher. `/home/assistant` does not exist on this host.

### 2.2 Sync Bridge <-> Server

Flow:

```
Phone --getUpdates?timeout=30--> Bot (grammY) --authMiddleware--> promptQueue
      --BasicAuth--> Soraacode Server (Effect Stream SSE /global/event or /event/subscribe) --> Atria/OpenRouter
      <--SSE 30s idle, reconnect 1s->15s exponential--> event-subscription-service --> summaryAggregator
      --editMessageText/sendDocument--> Telegram --> Phone
      --pinnedMessageManager--> pinned status (tokens/cost)
```

Key files:

- `soraacode/client.js` SDK client `createSoraacodeClient({baseUrl, BasicAuth})` — all bridge calls go here.
- `soraacode/events.js` SSE core `subscribeToEvents(directory, cb)` tries `globalEvents.event()` then fallback `legacy event.subscribe`, `30s` idle timeout, `RECONNECT_BASE 1s->15s`, `normalizeEvent()` for payload differences, `setImmediate` yield to not block grammY.
- `soraacode/ready-lifecycle.js` `onReady()` -> `restoreAttachedCurrentSession()` or `trackBackgroundSessions`.
- `soraacode/auto-restart.js` monitor `300s` interval.
- `bot/services/event-subscription-service.js` 980+ lines aggregator: `summaryAggregator.setOnPartial/Complete/Tool/ToolFile/Subagent/Question/Permission/Thinking/Tokens/Cost/SessionCompacted/Idle/Error` + `ResponseStreamer`, `ToolCallStreamer`, `CompactProgressStreamer`, `ToolMessageBatcher`, `RunningToolTracker`, `assistantRunState`, `pinnedMessageManager`.

Ceraa equiv: `internal/telegram/agent-bridge.go:38` `runAgent` does `llm.Stream` loop with `sessionstore` and `operation.LocalManager`, callbacks `onReasoning/onTool/onAnswer` -> `bot.go:288` handlePrompt edits thinking message. No SSE, no summaryAggregator fanout.

Extraction: port SSE fallback + reconnect into `agent-bridge.go`, extend `coordinator.go` callbacks with `OnThinking/OnPermission/OnQuestion/OnToolFile`.

### 2.3 Managers (State Machines)

- `app/managers/attach-manager.js` followed session tracking.
- `assistant-run-state-manager.js` `startRun/finishRun`, `hasCompletedResponse`, `elapsedMs`.
- `background-session-manager.js` `trackBackgroundSessions` -> `buildBackgroundSessionOpenKeyboard`.
- `foreground-session-state-manager.js` `markIdle/Busy`.
- `prompt-queue-manager.js` FIFO `dispatchNextQueuedPrompt` after `sessionIdle`.
- `interaction-manager.js` + `permission-manager.js` generation `resolveRequest` + `question-manager.js` poll.
- `abort-suppression-manager.js` `USER_ABORT 90s` window.
- `summary-aggregation-manager.js` central fanout.

Ceraa has `harness/inbox/inbox.go:18` dedup `RequestID` and `bot.go:213` `allowID` check, no queue, no suppression.

### 2.4 Bot Layer

- Commands 24 files (`start/new/sessions/open/models/projects/mcp/skills/worktree/task/compaction/delete/rename/ls/messages/settings/status/help/abort/detach`).
- Callbacks 18 files (`agent/model/permission/question/file-browser/project`).
- Handlers 10 files (`text-message` merge window `1500ms`, `document/photo/voice` STT via `whisper-large-v3-turbo`, `media-group`, `rich-message` via `remark-gfm`).
- Menus 13 files (`inline-menu` builder, `agent/model/project/session/question/permission/file-browser/settings/context-control/worktree`).
- Middleware 4 (`auth`, `interaction-guard`, `stale-update`, `unknown-command`).
- Rendering 12 files (`pipeline`, `block-parser`, `chunker`, `markdown-to-telegram-v2`, `limits 4096` chunking).
- Streaming 6 (`response-streamer` edit vs draft, `tool-call-streamer`, `running-tool-tracker` tick `10s` max `2h`, `stream-throttle`, `compact-progress`).
- Pinned 3 (`pinned-message-manager` tokens/cost/context/files).

Ceraa: `bot.go` switches on `/start/help/menu/new/model/agent/keyboard/apilog`, `callback.go` handles `close/menu`, `menus.Hub()` is fully built, `keyboard.Main()` reply per §2.5, no STT/TTS, no chunker beyond `4000` truncate.

### 2.5 Reply Keyboard Contract

A custom reply keyboard is not chat state the bot owns. It is a property of the
messages that carry it, and the following govern every send path. Each was
established against the live API, not inferred from the docs.

1. **A carrier message is required.** There is no endpoint that sets a reply
   keyboard without `sendMessage`. The keyboard exists only while at least one
   message carrying it survives; delete the carriers and it is gone.
2. **`is_persistent` is not durability.** It asks the client to keep showing the
   keyboard while the *regular* on-screen keyboard is hidden. It does not survive
   deletion of the message that carried it.
3. **Bots are never told about deletions.** `getUpdates` is called with
   `allowed_updates=["message","callback_query"]`; there is no deletion event at
   all. The bot can re-assert but never react, so the only defence is
   redundancy — every user-facing reply is a carrier, and losing any single
   message does not lose the keyboard.
4. **`reply_markup` is one of four mutually exclusive kinds** —
   `ReplyKeyboardMarkup`, `ReplyKeyboardRemove`, `InlineKeyboardMarkup`,
   `ForceReply`. A message carries buttons or the keyboard, never both, so every
   menu necessarily displaces the keyboard.
5. **An edit replaces `reply_markup`, it does not inherit it.** Every edit that
   publishes user-visible text must carry the keyboard itself. Attaching it once
   at message creation is not sufficient, because the next edit strips it.

Send-path map. Getting this wrong is what broke the keyboard repeatedly:

| path | API method | keyboard |
| --- | --- | --- |
| `send()` | `sendMessage` | `keyboard.Main()` |
| `sendPlainMessage()` | `sendMessage` | `keyboard.Main()` |
| `sendMenuMarkup()` | `sendMessage` | inline only — cannot carry both |
| `newRunRenderer()` | `sendRichMessage` | none; attached after, see below |
| `editTelegramMessage()` | `editMessageText` | none — use `editTelegramMessageWithKeyboard` |
| `editTelegramHTMLMessage()` | `editMessageText` | `keyboard.Main()` |

**Rich endpoint.** `sendRichMessage` is private and undocumented, and it is the
live path: a run creates its assistant message through it, not through a plain
send. Its payload is exactly `chat_id` plus `rich_message` and must be treated as
fixed — adding `reply_markup` to it attached the keyboard and simultaneously broke
the endpoint's own rendering of tool calls and thoughts, while still returning
`ok:true`. The keyboard is therefore attached afterwards by a separate
`editMessageReplyMarkup` call, which changes only the markup and leaves rendered
content alone. The rich *edit* is rejected outright with `rich edit is
unavailable`, so streaming always falls back to plain `editMessageText`.

**`/keyboard` reset.** Re-sending a keyboard to a client that believes it already
has one can be a no-op, which is the stuck state. `handleKeyboard` sends
`ReplyKeyboardRemove` first and the keyboard second, forcing a rebuild; this is
the closest available equivalent of a cache flush and the only lever there is.
Its removal message is deleted afterwards, and since it carries no keyboard,
deleting it cannot take a keyboard down.

### 2.6 Telegram API Tracing

`/apilog` toggles tracing at runtime; `/apilog off` disables it. Tracing is on at
boot because the failure mode it exists for is silent. One line per call:

```
tgapi <method> markup=<kind> textlen=<n> verdict=<ok|REJECTED|HTTP n> raw=<response>
```

`markup` is the field that matters. A call that should carry a reply keyboard and
logs `markup=none` is the bug, visible immediately; `markup=reply_keyboard` with
`verdict=ok` proves the request was well formed and accepted, and nothing more.
`ok:true` means the API accepted the call, never that a client rendered it — the
same signature appeared for a keyboard a client ignored and for a rich message
that delivered nothing usable.

The trace is written through `logger.Warn`, and the logger prefers its legacy
compat path when that file exists, so traces land in
`/workspace/.soraacode/logs/bridge.log` and **not** under `CERAA_HOME`. Read
`internal/logger/logger.go:26` before concluding a log is missing.

The method name is taken from the last URL path segment, since the bot token sits
in the path and must never reach a log.

**Testing rule this exposed.** The suite must not encode a belief about the
remote API that the remote API does not hold. A stub rejecting `sendRichMessage`
with a `400` — taken from one early probe of an empty payload — routed every
keyboard test through a fallback branch that production never executes, so the
whole suite was green while validating dead code. When a stub disagrees with
observed production behaviour, the stub is wrong. Assert on the call that decides
the outcome, not on the setup that precedes it.

## 3. Full Feature Inventory — Ceraa vs Soraacode

### 3.1 Session Engine

Soraacode: `agent/core/src/session.ts` `Session.Service` with `list/create/get/messages/context/events/history/switchAgent/switchModel/prompt/shell/skill/compact/wait/interrupt/revert`, Drizzle `SessionTable/MessageTable`, `message-updater.ts` streaming, `execution/local.ts`, `runner/llm.ts` `toLlmMessage`, `run-coordinator.ts` concurrent tools, `compaction.ts` + `context-epoch.ts` summarization, `revert.ts` + `snapshot.ts` undo, `todo.ts` persisted `TodoWrite`.

Ceraa: `harness/sessionstore/store.go` JSON `Session{ID,Messages,Operations,Version,ParentID}` `Load/Save/Fork`, `harness/coordinator/coordinator.go` `RunAsync` event loop. Missing SQL history, compaction, revert, todo, token tracking.

### 3.2 Tool System (12 vs 6)

Soraacode: `tool/registry.ts` permission-filtered `whollyDisabled`, `bash`, `read`+`read-filesystem`, `write`+`edit`+`apply_patch`, `glob`, `grep` via `ripgrep/binary.ts`, `webfetch` Exa, `websearch`, `question` poll, `todowrite`, `skill` discovery, `shell` PTY with ID, `tool-output-store.ts` bounding + `outputPaths` -> `InputFile`.

Ceraa: `harness/tool/registry.go:240` `bash/read/write/glob/grep/view_image/webfetch/websearch/fts_search`, `harness/operation/operation.go:119` goroutines, `harness/primitives/primitives.go:18` bounded. Missing `edit/apply_patch`, `question`, `skill`, `todowrite`, permission, output store. New `fts_search` via `harness/search/fts.go` is Ceraa-only advantage.

### 3.3 LLM Layer

Soraacode: `agent/llm/src/llm.ts` `request/stream/generateObject`, `route/client.ts` `executor.ts`, protocols 7 files `anthropic/openai/openai-compatible/openai-responses/gemini/bedrock/shared`, providers 8 `anthropic/openai/google/azure/bedrock/openrouter/xai/cloudflare/github-copilot`, `schema/LLMRequest`.

Ceraa: `harness/llm/client.go:110` OpenAI-compatible `Stream` with retry `3`, `model.go`. Missing protocol translation, `generateObject`, Bedrock/Gemini.

### 3.4 Filesystem/Workspace

Soraacode: `filesystem.ts` via `@ff-labs/fff-bun` Parcel watcher, `ignore`/`protected`, `workspace.ts` `ProjectV2.resolve`, `location.ts`, `worktree` adapter, `file-mutation.ts`, `ripgrep.ts`.

Ceraa: `harness/primitives` + `harness/search` only.

### 3.5 Config & Auth

Soraacode: `config.ts` layered `global ~/.config/soraacode` + `project soraacode.jsonc` + `.soraacode` dirs, 15 sub-configs `agent/attachments/command/compaction/mcp/provider/permission`, `credential.ts` + `account.ts` SQL.

Ceraa: `internal/config/config.go:10` `CERAA_API_URL/KEY/MODEL`, `internal/secret/secret.go` AES `secret.key/secrets.json`, `internal/codexauth/codexauth.go` polling.

### 3.6 Prompting

Soraacode: `prompt/system.txt`, `session/system.ts` + `instruction.ts` + `reminders.ts`, `instruction-context.ts` registry, `agent.ts` Plan/Build.

Ceraa: `internal/prompt/prompt.go` reads `prompt/system.txt` at startup as the single copy (no embedded duplicate), `harness/contextbuilder/builder.go` truncates.

### 3.7 Permissions/Skills/Plugins/MCP/LSP/PTY

Soraacode: `permission.ts` `Ruleset deny/allow`, `question.ts` interview, `skill.ts` discovery, `plugin.ts` host `github-copilot/openai codex`, `lsp/client.ts`, `pty.ts` tickets, `catalog.ts` slash commands.

Ceraa: none.

### 3.8 Database & Observability

Soraacode: `database/database.ts` Drizzle `~/.local/share/soraacode`, migrations, `observability/logging.ts` OTLP, `util/retry` `effect-flock` `ripgrep/binary`.

Ceraa: `harness/redact`, `harness/search` FTS, no OTLP.

### 3.9 Server API

Soraacode: `agent/soraacode/src/server/server.ts` headless `soraacode serve` with 12 route groups `config/control/event/file/instance/mcp/permission/project/provider/pty/question/session/sync/workspace` + SSE `global.event` + WebSocket tracker.

Ceraa: no server, only the `bin/ceraa start` poller.

## 4. Prioritized Extraction Plan

### P0 — Bridge Sync Parity

1. **SSE subscription** Port `soraacode/events.js` fallback + `30s` idle + `1s->15s` reconnect into `internal/telegram/agent-bridge.go:38`. Replace raw `getUpdates` poll with `subscribeToEvents` talking to harness.

2. **Summary fanout** Port `event-subscription-service.js` `setOn*` into `harness/coordinator/coordinator.go` extend `OnContent/OnReasoning/OnToolDone` with `OnThinking/OnPermission/OnQuestion/OnToolFile`.

3. **Prompt queue + guards** Port `prompt-queue-manager` FIFO + `interaction-manager` + `abort-suppression 90s` into `internal/telegram/bot.go:182` `IsDuplicate` + `allowID` check. Add channel queue.

4. **Rendering pipeline** Port `bot/render/limits.js` `4096` chunking + `markdown-to-telegram-v2` + `telegram-text.js` dedup into `internal/telegram` `sendWithKeyboard:62`. Add `pinned-message-manager` tokens/cost.

### P1 — Harness Richness

5. **Tool registry** Permission `whollyDisabled` + stale-tool guard -> `harness/tool/registry.go:32`.

6. **Output store** Bounding + `outputPaths` -> `harness/operation/operation.go:196` `ResultEvent.Output` + Telegram `InputFile` `sendDocument`.

7. **Compaction** `session/compaction.ts` summarization -> `harness/contextbuilder/builder.go:25` replace truncate with summary.

8. **Question/Permission flows** Inline poll + `allowOnce/Always/deny` -> `internal/telegram/menus/menus.go` + `callback.go:11`.

9. **Catalogs** `skills/command/mcp` discovery -> `harness/tool` skill.

### P2 — Ops

10. **Scheduled tasks** 5-file cron `TASK_LIMIT 10` `timeout 120m` -> new `harness/scheduler`.

11. **STT/TTS** `whisper-large-v3-turbo` + `edge-tts` + `voice-handler` -> Ceraa stub `Voice received` `bot.go:207`.

12. **File handling** `file-browser` + `document-extractor` + `photo/document` real download `sendDownloadedFile` -> `bot.go:195`.

13. **Workspace** `ProjectV2.resolve` + `LocationServiceMap` -> `harness/primitives` cwd paths plus `PROJECTS_EXCLUDED_PATHS`.

### P3 — Observability

14. **Logging** `logger.js` `~/.soraacode/logs/bridge.log` + `safeBackgroundTask` -> `~/.config/ceraa`.

15. **Utils** `retry` backoff, `effect-flock`, `ripgrep/binary`, `session/todo`, `session/revert` snapshot.

## 5. Implementation Notes for Go

- Keep module `ceraa` short per `AGENTS.md:5`, imports `ceraa/internal/...`.
- Binary `go build -o bin/ceraa .` Go 1.27 single.
- System prompt only from `prompt/system.txt`, one copy, read at startup, not embedded.
- Async-first coordinator already exists, extend dispatch to concurrent.
- Web tools via Exa/Parallel MCP already via `webfetch/websearch`.
- Use `modernc.org/sqlite` for FTS (already added), keep `WAL` mode, batch in transactions.
- Rate limit wrapper `withTelegramRateLimitRetry` max 5 for `editMessageText` already partially in `bot.go:71` `http.Post`.

## 6. Prompt Cache Breakpoints

Two different caching models, and using the wrong one is silently useless rather
than loudly broken.

**Implicit** is the default everywhere. You send the prompt and the provider finds
the longest common prefix with your previous request on its own. Nothing extra is
sent. This is what OpenAI-shaped and Gemini-shaped endpoints do, and it is what
Ceraa relied on until the API trace was added.

**Explicit breakpoints** mark specific content blocks with
`cache_control: {"type": "ephemeral"}`, and the provider caches everything up to
the end of each marked block. Up to four breakpoints. This is **Anthropic's**
convention.

### Explicit mode is Anthropic-shaped. Do not enable it elsewhere.

`cache_control` on content blocks is Anthropic's scheme, and the only other thing
that reliably honours it is OpenRouter, which carries it because it proxies to
Anthropic. Enable `explicit` for:

- Anthropic-direct endpoints (`*.anthropic.com`, Bedrock, Vertex)
- OpenRouter routes that resolve to an Anthropic model

Leave it `auto` (the default) for everything else, and specifically for:

- **OpenAI-compatible gateways.** They cache implicitly and ignore the marker.
  Atria (`api.atria-asi.ai`) is in this class: it reports `cached_tokens` without
  being asked, which is the implicit model.
- **Codex and Gemini.** `codex.go` and `gemini.go` build their own request bodies
  and never call `applyCacheBreakpoints`, so `explicit` does nothing on those paths
  regardless of the setting. Gemini also sends no `prompt_cache_key` at all.

Enabling it on a provider that ignores it is pure downside: system content is
reshaped from a string into a block array, which is a request-shape change for
every provider, in exchange for nothing.

### The three things that make explicit mode work, or not

Each was verified by a test that fails without it.

1. **The marker goes on a content block, not the request envelope.** A top-level
   `cache_control` is not a field the API reads. It is ignored without complaint,
   which is exactly what the first implementation did: it returned 200 and cached
   nothing, and two tests pinned that behaviour in place.
2. **The marked block must clear the provider's minimum cacheable size**, 1024
   tokens here. `prompt/system.txt` is 5,557 bytes, about 1,390 tokens by this
   codebase's own `len(s)/4` estimator, so the system block **does** clear the
   floor and is marked. This was written when the file was around 768 tokens and
   genuinely did fall below it; the figure went stale without the conclusion
   moving with it. The breakpoint that matters is still on the **last stable
   message** — the conversation, which in a long session is the overwhelming
   majority of the prompt.
3. **Blocks must reconcatenate to the original bytes.** The seam lands *after* the
   existing separator and blocks concatenate plainly. Trimming the separator and
   re-adding it on join produced a prompt one byte longer than the un-split form,
   which changes the prefix on every request and defeats the cache it was enabling.

The seam must also not be inferred from a part index: the identity block is
optional, so without it the date moves from index 2 to index 1 and an index rule
caches the date, re-reading the whole prefix on every rollover.
`systemPromptParts` returns the stable count alongside the parts so the two cannot
drift.

### TTL is opt-in, and priced

| operation | multiplier vs base input | break-even |
| --- | --- | --- |
| 5-minute cache write | 1.25x | 1 read |
| 1-hour cache write | 2x | 2 reads |
| cache read | 0.1x | — |

`ttl=1h` is not the default at any tier. On a provider that never serves a read
the premium is a straight loss, and the write side is often invisible: Atria
reports no `cache_creation_input_tokens` at all, so its write cost cannot be
checked from our side. An unparseable TTL falls back to the default rather than
being forwarded, since a 400 costs the whole run.

### Two cache ratios, and they are not comparable

Providers and harnesses quote different denominators, which is why figures quoted
against each other are meaningless. Measured on one Atria run:

| metric | value | meaning |
| --- | --- | --- |
| provider dashboard | 90% | 42 of 47 requests *read* from cache |
| `CacheReadRatio()` | 33.5% | share of input *tokens* that came from cache |

Both were true at once, from byte-identical numbers, and both climbed as the
session warmed (77%→90% and 31.5%→39.5%). The dashboard figure is request-level:
no token denominator reproduces it. Quote which one you mean, or the comparison is
noise.

## 7. Next Steps

1. Implement P0 1-4 first — gives Ceraa same reliability as soraacode bridge.
2. Then P1 5-9 for tool parity.
3. P2/P3 as needed.

All paths above are absolute under `/workspace/soraacode` or `/workspace/ceraa` ready for `Read`/`Grep`.

## 8. Cline Account auth discovery

WorkOS device authorization is identity proof, not a Cline gateway credential.
A completed device approval must then be exchanged at Cline's own API:

```text
POST https://api.cline.bot/api/v1/auth/register
Content-Type: application/json
{
  "accessToken": "<WorkOS access token>",
  "refreshToken": "<WorkOS refresh token>"
}
```

The account response uses camelCase and must contain both account tokens:

```text
{
  "success": true,
  "data": {
    "accessToken": "<Cline account token>",
    "refreshToken": "<Cline account refresh token>",
    "tokenType": "Bearer",
    "expiresAt": "<RFC 3339 timestamp>",
    "userInfo": {
      "email": "<account email>",
      "clineUserId": "<account ID>"
    }
  }
}
```

Refresh is a separate JSON call on Cline's API:

```text
POST https://api.cline.bot/api/v1/auth/refresh
Content-Type: application/json
{
  "refreshToken": "<Cline account refresh token>",
  "grantType": "refresh_token"
}
```

Ceraa stores the raw account token and prefixes it on the wire as
`workos:<account token>`. Gateway requests also send the official Cline CLI
identity and use the active Telegram session for `X-Task-ID`.

Credentials issued through registration are marked `kind: "cline-account"`.
Older stored WorkOS identity tokens have no kind and are never sent to the
gateway; `Resolve` exchanges them for an account credential while they remain
usable. An expired legacy sign-in without a usable refresh token requires a new
device approval.

This contract is encoded in `internal/clineauth`, especially the end-to-end
device registration, JSON refresh, `workos:` marker, legacy-upgrade, and
official CLI identity tests. The implementation was deployed in commit
`6553447`, after which a live Cline request succeeded.

## 9. A WAF that blocks Go's default User-Agent

`api.cline.bot` and `inference-api.nousresearch.com` both sit behind a bot
protection layer that answers **403 with a Cloudflare HTML page** when the
`User-Agent` is Go's default. Measured against the Hermes inference host with an
otherwise identical, unauthenticated request:

| User-Agent | Result |
| --- | --- |
| *(unset, so `Go-http-client/1.1`)* | 403 Cloudflare "Attention Required" page |
| `hermes-cli` | 400 JSON from the API itself |
| browser UA | 400 JSON from the API itself |

Two consequences worth remembering:

1. **The block is on the product token, not on the request.** Nothing about the
   body, the credential, or the model matters.
2. **The failure reads as an authentication problem and is not one.** The 403 body
   is HTML, so it surfaces as `provider error 403: <!DOCTYPE html> …` and invites a
   re-login that cannot help. If a provider answers 403 with a web page, suspect the
   edge before the credential.

The Hermes client sets the same header on its own requests, and its
`providers/base.py` says why: *"some providers sit behind a WAF that returns 403"* for
the default client UA. Ceraa sends `User-Agent: hermes-cli` on both inference and
authorization calls (`internal/hermesauth/headers.go`). The value is the bare
product token, not a version: the WAF keys on `hermes-cli`, and a version number
here would be a claim about a client we are not.

## 10. PKCE is two halves, and one of them is easy to drop

A device flow with PKCE sends `code_challenge` when it **starts** and
`code_verifier` when it **collects the token**. Generating a pair and sending only
the challenge produces a login that requests a code, gets approved, and then fails
at the last step with the provider's own `code_verifier is required`.

`oauthdevice.Dialect` therefore carries both `ExtraCodeParams` (challenge) and
`ExtraTokenParams` (verifier), and `minimaxauth.Dialect` takes the whole
`pkcePair` rather than a challenge string — so the two halves cannot be passed
apart again.

## 11. MiniMax: a borrowed OAuth client is not the same as a working one

MiniMax's own CLI (`github.com/MiniMax-AI/cli`, `src/auth/oauth.ts`) uses:

| field | value |
| --- | --- |
| client id | `659cf4c1-615c-45f6-a5f6-4bf15eb476e5` ("MiniMax CLI") |
| OAuth host | `account.minimax.io` / `account.minimaxi.com` |
| paths | `/oauth2/device/code`, `/oauth2/token` |
| scope | `openid profile coding_plan` |
| grant | RFC 8628 device-code, with `code_verifier` |
| inference | `{base}/anthropic/v1/messages` |

Ceraa originally used client id `78257093-…` — **OpenClaw's** — and the scope
`group_id profile model.completion`, which is the *API-key* provider's scope. Both
wrong, and only visible in the browser: the consent page read *"Sign in with
MINIMAX to OpenClaw"* and offered **"Authorize & Start 1-Day Free Trial"**. The
token was structurally fine; the user was granting a stranger's registration a
trial.

Switching to MiniMax's *CLI* client and `coding_plan` scope fixed the stranger's
name — the consent page stopped reading "Sign in with MINIMAX to OpenClaw" — but
**still activated a Token Plan trial rather than an existing subscription**. That
client authorizes as "MiniMax CLI", which is not a coding agent, and the account
host answers an agent-less grant with a one-day trial. §14 is the correction. The
general lesson stands and cost three attempts to learn:

**a provider that works is not the same as a provider that is correct**, and
neither is the same as **the provider's client for the product you actually are**.
The client id decides whose registration the user authorizes, what they are
offered, and which token comes back — and a vendor publishes a different client
per product.

## 12. A tool block's seed and its fragments are alternatives, not halves

Symptom, from a real session: the model called `bash`, the tool result came back,
and the **second** request died with

```
encode messages request: json: error calling MarshalJSON for type
*jsontext.Value: invalid character '{' after top-level value
```

The first request encoded fine, which is what made it look impossible. The
session showed the other half of it: a `bash` tool call with **empty arguments**
and an empty result, recorded as a failed run.

Cause, in `harness/llm/anthropic.go`. A streamed `tool_use` block arrives as

| event | payload |
| --- | --- |
| `content_block_start` | `input: {}` — the seed, an empty object |
| `content_block_delta` ×N | `input_json_delta` fragments that together form the **whole** object |
| `content_block_stop` | — |

Both were written into one buffer, so the arguments came out as
`{}{"command":"ls"}`: two top-level values. That value went onto the wire as a
`json.RawMessage` with no validation, and `encoding/json` rejects it. The empty
arguments in the session are the same defect seen from the other end — the
malformed value never reached the tool.

Fixed by keeping the seed and the fragments apart, with the fragments
authoritative when any arrive (`toolInputBuilder`). A block that streams no
fragments at all falls back to the seed, or to `{}`.

Two things kept this green, and both are worth naming:

- The existing stream test fed **exactly** this event shape and passed, because
  it asserted `strings.Contains(args, "/tmp/x")` — and `{}{"path":"/tmp/x"}`
  contains `/tmp/x`. A substring assertion on a value that should be a single
  JSON document cannot see a second document. It now asserts equality and
  `json.Valid`.
- A `tool_use` block with neither input nor fragments emitted **no tool call at
  all**, because the buffer was only created when input was present. A call the
  model made vanished silently, which is worse than a malformed one. The builder
  is now registered at `content_block_start` regardless.

This is not MiniMax-specific. Every Anthropic-shaped endpoint sends `input:{}` on
start, so the same failure was latent on the Cline and Hermes transports.

The general lesson: **partial JSON must be assembled from exactly one source.**
A seed value and a stream of fragments look like halves of one document and are
in fact alternatives, and appending alternatives produces a document that is
syntactically valid enough to pass a substring check and not valid enough to
encode.

## 13. MiniMax: the model list is not the authority, and 200 means nothing

Two findings, both from asking the live service rather than reading code.

**The right repository is `MiniMax-AI/minimax-code`, not `MiniMax-AI/cli`.** The
OAuth client details in §11 came from `cli`, which is what Ceraa is built on and
which remains correct for client id, scope and endpoints. But `minimax-code` is
the product the open-source announcement refers to, and it is the one that names
the current models — at 0.5.6 it references `MiniMax-M3.1`, which `cli` does not.
Both are worth having; they are not the same project and only one lists the models.

**`MiniMax-M3.1-Flash-Preview` is served, and is not in `/v1/models`.** The
account's own list is stale — it returns the M3/M2 series with `has_more: false`
and no M3.1 at all. The Messages API serves the model, and
`TestLiveEveryServedModelIDIsHonoured` confirms it.

The dangerous part is how it says yes:

| requested | HTTP | `model` in the response |
| --- | --- | --- |
| `MiniMax-M3` | 200 | `MiniMax-M3` |
| `MiniMax-M3.1` | 200 | **`MiniMax-M3`** |
| `MiniMax-M3.1-Flash-Preview` | 200 | **`MiniMax-M3.1-Flash-Preview`** |
| `MiniMax-M3.1-Flash` | 200 | **`MiniMax-M3`** |
| `MiniMax-M3-Flash-Preview` | 200 | **`MiniMax-M3`** |

**The endpoint answers 200 to any model id at all and quietly serves M3.** So a
typo, a renamed model, or a model that does not exist is indistinguishable from a
working one by status code, by a completion, or by a plausible reply. The only
reliable signal is the `model` field the response echoes back.

The two failures run in opposite directions and both are expensive:

- a real model missing from a list looks **unavailable**, so it is never tried;
- an absent model looks **available**, so it is shipped as though it had been
  used, and every run quietly costs the price of M3.

`MiniMax-M3.1-Flash-Preview` also reports usage in a different shape from M3 —
`input_tokens: 151` with `cache_read: 60` and no `service_tier`, against M3's
`42`/`128` with `service_tier: standard` — which is independent evidence that two
distinct models answered, not just a rewritten field.

This also corrects a comment that had been sitting in `subscription.go` claiming
`MiniMax-M2.7` was served only by the OpenAI-compatible host. The Messages API
answers 200 with `model: "MiniMax-M2.7"`, so it is served on the subscription path
too.

The general lesson: **a provider that agrees with you is not a provider that told
you the truth.** Compare the echoed identity against what you asked for, or you
are reading your own request back.

## 14. MiniMax grants: one host, two protocols, and three client ids

§11 fixed the wrong name on the consent page and got a one-day trial for it. The
grant was still wrong, and the fix belongs to a different repository.

### The two repositories are not the same project

`MiniMax-AI/cli` and `MiniMax-AI/minimax-code` both exist, both are open source,
and only one of them is a coding agent. `cli` is what Ceraa's OAuth details came
from and remains the right reference for the portal paths. `minimax-code` is the
product, and its `packages/oauth-core` is where the agent grant lives.

### The grant itself

| | CLI grant (was) | agent grant (now) |
| --- | --- | --- |
| `client_id` | `659cf4c1-…4bf15eb476e5` | `mcode-public` |
| `scope` | `openid profile coding_plan` | `agent.default` |
| `audience` | not sent | `agent-backend` |
| consent reads | "MiniMax CLI" | the coding agent |
| offered | one-day free trial | the account's Token Plan |

`audience` is the parameter whose absence does not fail. The account host mints a
token per audience, so omitting it does not refuse the request — it returns a
token for no particular backend, and the mismatch surfaces much later somewhere
else. `minimax-code` sends it on all three requests: the device code, the token
exchange and the refresh. Ceraa sends it on the device code and the refresh; the
token exchange carries the PKCE verifier instead, which is where
`minimax-code` puts it too.

### Two dialects from the same paths, and why the client id is not the only change

This is the part that would have broken the login. Both grants are served by
`/oauth2/device/code` and `/oauth2/token`, and the responses **disagree about
their own units**:

| field | CLI grant | agent grant |
| --- | --- | --- |
| expiry | `1790575373976` — absolute epoch **ms** | `300` — relative **seconds** |
| interval | `3000` — **ms** | `3` — **seconds** |
| failure envelope | `base_resp.status_code` | standard `error` |
| verification URI | `platform.minimax.io/…?client=MiniMax+CLI` | `account.minimax.io/oauth-authorize` |
| complete URI | absent | **present**, code pre-filled |

Swapping the client id while keeping the CLI dialect would have produced a login
that cannot complete and says nothing about why: `expires_in: 300` read as an
absolute epoch is **1970**, so the flow is born expired, and `interval: 3` read as
milliseconds is three nanoseconds between polls against the token endpoint.

The expiry flags are therefore a property of **the grant**, not of MiniMax. This
has now bitten twice in the same file — the absolute-expiry read was previously
wrong in the other direction and produced the year 58709 — so
`TestDialectNamesEveryDivergence` asserts the two flags are **absent** rather than
leaving them unwritten, and `TestLiveGrantIsUnderstood` checks the live response
yields a five-minute expiry and a tap-to-open link.

### A credential from another grant is refused

Nothing about a token from the wrong grant looks wrong. It is structurally valid
and it works, and using it quietly keeps the trial the previous grant started. The
stored record now carries `client_id`, `scope` and `audience`, and
`checkGrant` refuses a mismatch on any of the three — including a record with none
of them, which predates the field and was issued by a client id no longer named
in the source. `ErrGrantMismatch` is distinct from `ErrNoCredential` so the menu
can say "sign in again" rather than "never signed in".

The general lesson: **a credential is not valid, it is valid for a grant.** When
the grant you ask for changes, the credential you hold is a different thing and
has to be re-earned, or the old one keeps granting what it was granted.

### A probe that deleted the field it was looking for

The first attempt at this change failed in production with

```
MiniMax sign-in did not complete.
device_code and code_verifier are required
```

because the dialect was told to poll `user_code`. The reason is worth keeping,
because it is not a reasoning error — it is an evidence error, and the evidence
was sanitized by the tool that produced it.

A probe requested a device code and printed the response. It did so after
`delete(decoded, "device_code")`, so that a credential half could not reach the
log. The conclusion drawn from that output was "the response carries no
`device_code`". The response carried one, 43 characters long, on every request.
The field was never missing; it was missing from the report.

A second probe that printed **field names and lengths only**, and no values, found
it immediately. The rule that would have prevented this: **sanitize by shape, not
by deleting the key you are about to conclude is absent.** A field's presence is
the finding, and deleting it removes exactly the evidence.

Three tests now reproduce the failure, and the stub that reproduces it returns
*both* codes, because the first stub returned only `user_code` and therefore
agreed with the wrong dialect — the test that should have caught this was
modelling the grant we were moving away from:

| test | fails with the wrong dialect |
| --- | --- |
| `TestTokenPollCarriesTheVerifier` | login fails with the production message |
| `TestDialectNamesEveryDivergence` | code field is not `device_code` |
| `TestTheUserCodeIsTheFallbackNotTheOnlyCode` | the device_code case never completes |

`Dialect` gained `FallbackCodeField` so the reader prefers `device_code` and
falls back to `user_code`, which is what the reference client does
(`standardDeviceCode ?? userCode`). One field cannot express "the agent grant
returns both and the CLI grant returns only the second", and guessing wrong is
not a parse failure: the poll is sent, the endpoint rejects it, and the login
reports that the user did not finish.

### The grant's token is not accepted by the platform API

Sign-in succeeded — `minimax activate: provider=minimax model=MiniMax-M3` in the
log — and then every inference request failed with

```
provider error 401: login fail: Please carry the API secret key in the
'X-Api-Key' field of the request header
```

The login was never the problem. The token is real, and it is not an API secret
key: it is an agent token, and only one host takes it. Probing the stored token
against each host, in each header style, settles it:

| endpoint | `x-api-key` | `Authorization: Bearer` |
| --- | --- | --- |
| `api.minimax.io/anthropic/v1/messages` | 401 | 401 |
| `api.minimax.io/v1/messages` | 404 | 404 |
| **`agent.minimax.io/mavis/api/v1/llm/v1/messages`** | 401 `token is required` | **200** |
| `agent.minimax.io/mavis/api/v1/llm/messages` | 401 | 404 |

So the two disagree on **both** the host and the header, and each 401 names the
header the other one wants. The transport hardcoded `x-api-key`, which is correct
for Anthropic and for the platform API, so a fully correct OAuth flow produced a
provider that could not be called once.

`ProviderConfig.MessagesAuthStyle` now carries the choice, and
`minimaxauth.BaseURLFor` / `MessagesAuthFor` hand out the host and the header
together. The host is taken from the **grant**, not from the stored profile,
because it is a property of the grant: a profile left on the platform URL signs in
correctly and then 401s on every request for a credential the login cannot have.

### What the agent backend serves, and what it does not

Its `/models` endpoint lists only `MiniMax-M2.5`, which is wrong — `MiniMax-M3`
answers there. The echo check is the only usable signal again:

| requested | agent backend |
| --- | --- |
| `MiniMax-M3` | real |
| `MiniMax-M2.7` | real |
| `MiniMax-M2.5` | real |
| `MiniMax-M3.1` | phantom → served `MiniMax-M3` |
| **`MiniMax-M3.1-Flash-Preview`** | **phantom → served `MiniMax-M3`** |

`MiniMax-M3.1-Flash-Preview` is real on `api.minimax.io/anthropic` and a phantom
on the agent backend. So the grant and the model are coupled: the agent grant
buys the account's own plan and cannot reach the Flash preview, and the platform
API reaches the Flash preview only with the CLI grant that started a one-day
trial. That is a real trade-off, not something to paper over, and the model list
for the subscription was narrowed to what the agent backend actually honours.

The general lesson: **a successful authentication is not a reachable service.**
The credential, the host, and the header are three separate agreements, and
getting the first two right says nothing about the third.

## 15. The cache seam is a wall, not a slope

The system prompt is assembled from parts and split at a seam, with a cache
breakpoint placed at the boundary. Everything before it is cached; everything
after is not cached at all.

The parts were ordered by this reasoning:

> Prefix caching is positional, so a fact placed later costs less: when the date
> rolls over, everything before it still hits and only the remainder is re-read.

Which is true, and about the wrong thing. Within the cached prefix, later is
cheaper. Past the seam, "later" does not mean cheaper — it means **never
cached**. The two cases are not a gradient, they are a wall, and the comment was
reasoning about the first while the code lived in the second.

The order was identity, prompt, **date, workspace, skills, memory**, with the
seam after the prompt. So:

| part | changes | was |
| --- | --- | --- |
| `<workspace>` | when the user switches project | past the seam |
| `<approved-skills>` | when a skill is approved | past the seam |
| `<current-date>` | daily | past the seam |

The two rarest parts were downstream of the most frequent one, and all three
were downstream of the wall, paying full price on every request.

Reordered by how rarely a part changes, least volatile first:

| part | changes | now |
| --- | --- | --- |
| `<model-identity>` | on provider switch | cached |
| `prompt/system.txt` | never | cached |
| `<workspace>` | on project switch | **cached** |
| `<approved-skills>` | on approval | **cached** |
| `<current-date>` | daily | past the seam |
| memory | whenever the agent writes | past the seam |

Measured against the real prompt file with a workspace and two skills:

```
cached prefix (seam) : 4634 chars  1158 tok
never cached         : 5754 chars  1438 tok
```

The move is worth **~96 tokens per request** (330 + 56 chars). Switching project
now invalidates the 1,158-token prefix, which is a rare event against a saving
on every request.

**Memory is the real number and it is already correct.** 5,699 of the 5,754
uncached characters — 99% of the tail, about 1,425 tokens. It changes whenever
the agent writes to it, which is mid-session and often, so caching it would mean
re-reading the whole prefix on every memory edit. If the standing cost ever needs
attention, that block is where to look, not the seam.

The general lesson: **"cheaper" and "free" are different, and only one of them is
arranged for you.** A cache boundary is a cliff. Ordering within a cached region
optimises; ordering across the boundary decides whether a fact is paid for every
request or not at all, and the code read as though it were the former.

## 16. Reading an image returned its bytes as text

`read screenshot.png` did not fail. It returned the file's bytes, converted with
`string(b)`, capped at 5 MB. A 400 KB JPEG is roughly a hundred thousand tokens
of mojibake, spent silently before the model saw anything, and nothing in the
result said the read had gone wrong. The model is multimodal the whole time.

The fix attaches the picture. Four pieces were missing, and only the first is
obvious:

| layer | before |
| --- | --- |
| `operation` read | no image detection; `string(bytes)` |
| `llm.Item` | text only — no way to carry an image at all |
| Messages encoder | no image block, ever |
| chat encoder | no image block |
| `DescribeMedia` | no Anthropic path, so `view_image` fell through to chat-completions on a Messages host |

`DescribeMedia` had Gemini, Codex and OpenAI paths and no Anthropic one, so on
MiniMax `view_image` posted an OpenAI body to an `/anthropic` host. That was a
separate bug from the same root cause: the Messages transport had no media story
at all.

**Paths, not bytes.** A prepared screenshot is a few hundred kilobytes and a
session holds every past message, so the session stores `/tmp/shot.png` and the
encoder loads, resizes and re-encodes at send time. That keeps the session file
small and puts the format where the wire is. The resize is deterministic, so a
repeated request still matches the cached prefix.

A path that has since gone missing yields no block, so the turn degrades to the
result text — which already says what was attached — rather than failing.

**Live-verified, not assumed.** The probe image is an 8×8 generated PNG with
known pixels: `R=255 if (x+y)%2`, `G=0 if (x+y)%3 else 255`, `B=200`. MiniMax
answered:

> a vivid, multicolored grid or pixelated pattern… **magenta/hot pink** in large
> rectangular blocks, **bright cyan/turquoise** filling many of the square cells,
> **deep blue/purple** scattered throughout as darker squares

That is a description of the pixels, not of the filename. A filename-based
guess would not produce that palette.

The general lesson: **a tool that cannot do something must say so, not return
something shaped like it worked.** A read of an image returned a string, the type
the caller expected, containing nothing the caller wanted. The status was
`completed` throughout.

## 17. Two edit tools, named for scale, guided from the prompt

`edit` replaced one exact occurrence. Five separate edits cost five round trips
and five chances to leave a file half-changed, so a second tool applies a set as
one write, all or nothing. Both are kept, because they are optimal at different
sizes — and the names say which is which:

| tool | for | cost |
| --- | --- | --- |
| `edit_line` | one change | 118 tok |
| `batch_edit_file` | several changes, one file, one write | 178 tok |

`edit` becomes `edit_line`, and the stored operation type `edit` still runs, so
sessions written before the rename are unaffected. The model can also say `edit`
or `file_edit` and land on `edit_line` through the canonical-name map.

### Where the boundary is stated, and why it is not in the description

The first attempt put "use this for changes spread through a file, use
edit_line for a single one" into the two descriptions, and
`TestDescriptionsCarryNoUsageGuidance` failed both. The convention is deliberate:

> a description is the tool's **contract** — what it does, what it needs, how it
> fails. *Which of two sibling tools to reach for* is **guidance**, and guidance
> belongs in the prompt.

The test matches the shape of the mistake across ten phrasings rather than one
string, so it cannot be satisfied by rewording. What belongs in a description is
the **failure mode**, and that earned its place in both: `edit_line` states that
it fails without writing if `old_text` is absent or matches twice and names the
count, because a tool that fails silently is worse than one that is missing — the
model believes it edited a file that is unchanged.

The scale boundary went into the prompt's `<toolrules>`, next to the line it
replaced.

### Live-verified, including the choice

`TestLiveTheModelReachesForBatchEditFile` offers the model all 15 tools and asks
for three changes to one file. It chose `batch_edit_file`, emitted all three in
a single call, and the real `Translate` accepted them:

```
MODEL CHOSE: batch_edit_file
{"edits": [{"new_text": "DEBUG = True", "old_text": "DEBUG = False"}, …], "path": "/srv/app/config.py"}
TRANSLATED OK: type=batch_edit_file edits=3
```

Two details the live run corrected, both of which a stub would have hidden:
`input_schema` is required rather than `parameters` (the chat shape is answered
with *"function parameters is empty"*), and the credential has to be taken
through `minimaxauth.Resolve` rather than read raw, because the stored access
token is the pre-refresh one and the endpoint answers 401 for it.

**Cost: +62 tokens** on the standing tool definitions, for two clearly-scoped
edit tools that both fail loudly.

## 18. Secrets: capability, not value

`/setsecret <name> <value>` already existed, and it had the problem it is meant to
solve: the value is **typed into the chat**, so it stays in the chat.

The replacement is a guided flow. The hub offers 🔑 Secrets, a keyboard of names,
and the **next message** is the value.

### Deletion is available, and is not a guarantee

The Bot API reference, verbatim:

> - A message can only be deleted if it was sent **less than 48 hours ago**.
> - **Bots can delete incoming messages in private chats.**

So it works for a 1:1 chat with the bot, with no admin right, and no test on a
real user message was needed to establish it. The 48-hour window is why a failed
delete is reported honestly rather than swallowed: a bot restarted after two days
cannot clean up, and the user needs to know that.

Telegram still holds a copy on its own servers and push notifications may already
have fired. The honest framing is **"so it is not sitting in your chat"**, not
"so it is gone".

### Store, then delete

Counter-intuitive, and deliberate. The value is already in Telegram's hands the
moment it is sent, so deleting first buys a smaller window at the cost of the
worst outcome: a failed store loses the secret outright, while a failed delete
leaves a message a person can remove by hand. **Loss is not recoverable; exposure
is.**

### The pending state needed a timeout

`handlePendingInput` consumes the **next** message unconditionally, with no
expiry. That is already a live hazard — abandon the Gemini-key prompt and your next
genuine request is swallowed and stored as a key. The capture carries a 5-minute
TTL, and expiry is a no-op so an abandoned prompt costs nothing.

### Use without reading

The model holds a **name**. Values never enter context.

| tool | for |
| --- | --- |
| `list_secrets` | list the names available, with lengths |
| `run_command_with_secret` | run a command with the value in its environment |

Neither has a "show me the value" mode, and a general `use_secret(secret, target)`
was deliberately not written: a free-form target is an exfiltration primitive with
one extra step.

The Hub's Secrets menu offers one row per stored secret, then "Add Secret", then
"Close". It used to offer a curated grid of one-tap names between them —
`openai_api_key`, `anthropic_api_key`, `xai_api_key`, `minimax_api_key`,
`openrouter_api_key`, `github_token`, `custom_api_key` — on the argument that a
mistyped free-form name creates a secret nothing ever reads. Seven guesses
crowded out the two rows that matter, and the risk they mitigated is handled
better elsewhere: `list_secrets` shows what is actually stored, so a name that
was never read is visible instead of merely suspected. The names are gone.

`set_provider_key` used to sit in this table, handing a stored credential to a
provider profile. It is gone, and with it the `setProviderCredential` seam in the
operation layer, the `attachSecretCredentialWriter` bridge helper, the
`profileNames` helper that existed only to fill out its error message, the prompt
line, and the registration. It was registered but unreachable: the writer was
defined and never called, so every call would have failed with "no provider
store is attached". Its test guarded a real property — that a value never enters
a spec or a result — so that guarantee was moved onto
`run_command_with_secret` instead of being deleted along with the tool.

**The spec carries the name and nothing else.** That is not tidiness — an
operation's `Spec.Args` is persisted as `SpecArgs`, so a value placed in a spec
would be written to disk in plain text and reloaded on every later request in that
session. Resolution happens inside the operation and the local is cleared after.

### Two controls that make the second tool safe at all

**Exact-value redaction.** `redact` was pattern-based — `sk-…`, `key=value`, URL
passwords. A user's own secret has no vendor prefix, so a random passphrase read
back by `env` sailed straight through. The process already *holds* the value, so it
is now matched literally: registered at startup, on every set, and again at
resolution, then scrubbed from every result, error, log and session write. Values
under 8 characters are not registered, because substring replacement would corrupt
unrelated text everywhere the value appeared.

**A deny-list.** The store holds Ceraa's own credentials beside user secrets —
`ceraa_minimax_global`, `codex_access_token`, `provider_api_key_custom`. A naive
"use any secret" tool would hand the model the account. Reserved prefixes are
refused by name, and it is a deny-list rather than an allow-list so a credential
added later is denied by default.

**The deny-list had a hole, and it was the provider key.** `list_secrets` was
built to return user names only, and the filter behind it is a list of reserved
*prefixes* — `ceraa_`, `codex_`, `hermes_`, `xai_`, `cline_`, `minimax_`. Provider
onboarding writes `provider_api_key_<providerID>`, which matches none of them, so
`IsInternal("provider_api_key_custom")` was `false`. The consequence was specific
and bad: a credential the agent bridge authenticates every request with was
visible to the model by name, and `run_command_with_secret` would inject it into a
command of the model's choosing. The only reason it was not already exploited is
that nothing had been pointed at it.

The lesson is not that one prefix was missing. It is that the prefix list looks
like a catalogue of the credentials that existed when it was written, and any
future writer that lands outside it fails silently — the credential is created,
stored, used, and treated as the user's, with nothing reporting the mismatch. A
deny-list can only be as good as its negative space. `provider_api_key_` is now
reserved, which fixes this one key, and the next name to be invented needs the
same check rather than a reminder.

### Verified, not asserted

Four tests on the properties rather than the code:

- the value never enters the spec that gets persisted, nor the result
- `echo $VAR`, `env | grep` and `printenv` all come back redacted
- the value is not on the command line, so `ps` cannot publish it
- a reserved name is refused with an error that says *reserved*

Cost: **+307 tokens** on the standing tool definitions.

## 19. A secret you cannot name is a secret you cannot use

Storing a secret from the Hub put the name in exactly one place: the Hub's own
menu. The model had `run_command_with_secret` and no way
to learn that `GitHub_token` existed, so it could only be used by whoever typed
the name into the conversation. The name was the safe half of the design and it
was the half the agent could not reach.

`list_secrets` closes that. It returns the user secret names and the length of
each value, and it takes the same route as `get_goal` — a `Runner`, read
directly rather than queued as an operation, since listing names mutates nothing
and has no business occupying the operation queue.

The filter is the security boundary, not the listing. `secret.ListUser` already
excludes Ceraa's own provider credentials, and that exclusion has to hold here:
a model that could enumerate `ceraa_*` and `codex_*` could aim
`run_command_with_secret` at them, and "the model only sees names" would become
a way to run the operator's provider keys through a command of the model's
choosing. The test asserts the reserved name is absent, not merely unshown, and
asserts no value appears in any form.

Cost: 281 characters of tool definition, about 70 tokens on every request, plus
one line in the prompt. The schema is empty because the tool takes no arguments;
it is a question, not a command.

### What a real bug looked like from the outside

The capture flow dropped two values in a row while reporting success. The
symptom from Telegram was identical both times: the value prompt appeared, the
value was sent, and nothing came back.

`handleSecretInput` took the armed entry out of the pending map, which removed
it, then called `handleCapturedSecret`, which took the same entry again, found
nothing, and returned without storing. The caller had already decided the
message was handled, so the value was dropped, the user's message stayed in the
chat, and no confirmation was sent. No error, anywhere, at any layer.

Two things had to change to find it, and both are now permanent.

Logging the transitions — by name and state, never by value — turned an
inference into a reading. The log showed two takes on one chat inside one
second, which is not a shape any correct code can produce. Silence had been the
only available evidence before, and silence is compatible with every hypothesis
at once.

The test had to start at the end. It asserted the arms: armed, then consumed.
That passed against the broken code, because the arms really did move correctly
while nothing was stored. A test that only checks state transitions cannot
distinguish a flow that hands the value to storage from one that hands it to
nowhere, so the test now ends on `secret.Get` returning the value the user would
otherwise have had to retype. Reintroducing the double take makes it fail with
the live symptom, which is the only evidence a regression test is worth.


## 20. A button that was never routed

Switching from MiniMax to xAI and opening Model to pick a model showed MiniMax
models. The switch had worked — the active provider was xai, the profile carried
`grok-4.7`, and `/model` listed xAI models correctly. The fault was one button.

`subscriptionMenu` emits `provider:<id>:models`. `handleCallback` matched
`provider:<id>:model:<model>` and nothing else, and there is no fallback for an
unhandled callback. So the Model button on every provider's screen did nothing:
the tap answered with a spinner and no other feedback. The user was left looking
at a list built before the switch, which was still correct when it was rendered
and had no way to say it was stale.

The model menu was never wrong, it was just never reached, and the surrounding
screen gave no hint that anything had been missed. That is worse than an error.
An error says the app is broken; a stale list says the app is working and the
user is holding the wrong information.

Two conventions had drifted. The menu resolver knew the model screen as
`<id>:models`; the button emitted `provider:<id>:models`. Both spellings are now
accepted, and `menus.SubscriptionModelMenu` exists so the callback that answers
the button can render the screen.

### The test that was not a test

The first version of the routing test asked whether a callback matched a list the
test itself carried. It passed. Removing the handler did not fail it, because the
list was not connected to the code it claimed to check. The `provider:` prefix
gave it a free pass, since every one of these buttons starts with that string.

Routing now lives in a pure `routeProviderCallback` that `handleCallback`
dispatches on, and the test asserts the real resolver accepts what the real menu
emits. Breaking the `models` case fails it, naming the button. That was verified
by breaking it on purpose, which the first version would not have survived.

The existing suite was what finally proved the refactor: extracting the routing
dropped Codex, and `TestProviderModelCallbackRoutes` failed on
`provider:codex:model:*` with the message "the button is dead". Codex has a model
list but its own activate and login callbacks, so the router keeps it for models
and deliberately refuses `provider:codex` and `provider:codex:relogin`. A test
written by someone who expected to catch this bug is the one that caught its
regression.

## 21. The permission prompt that could not be displayed

A task on xAI ran nineteen minutes and looked like a stalled model. It was not. The
agent was asking for permission, and the prompt never reached the phone.

Telegram rejects a message whose inline keyboard carries any `callback_data` longer
than 64 bytes — and it rejects the **whole message**, not the offending button. The
permission keyboard inlined the request id, the decision words and the tool name:

```
perm:allowOnce:<call id>:<tool>     76 bytes
perm:allowAlways:<call id>:<tool>   78 bytes
perm:deny:<call id>:<tool>          71 bytes
```

An xAI call id is 41 bytes, so most of the budget went to identifying the request.
The question buttons were worse, because they inlined the answer text as well:
`qans:<call id>:<option>` was 109 bytes for one ordinary sentence, leaving 17 bytes
of budget for the option. Any question with real options in it could not be
rendered at all.

What made this expensive to diagnose is that a rejected menu is indistinguishable
from a quiet one. `sendWithKeyboard` logged the 400 and carried on, the tool stayed
blocked on its five minute timeout, the retry asked again, and the loop looked like
a model that had stopped responding. The only trace was two `BUTTON_DATA_INVALID`
lines buried in the API log, and the event bus publishes no text or turn events, so
the UI had nothing to show during the silence either.

Nothing unbounded goes in `callback_data` now. Each pending request gets a 16
character random token, and the request id, tool name and answer text stay in
`callbackTokens` on this side. The permission keyboard is `perm:<token>:a|s|d` at 22
bytes; a question option is `qans:<token>` at 21 bytes whatever the answer says.
Tokens are single use, so a second tap on a stale message cannot answer a request
that has since been replaced, and they expire on a sweep so an unanswered prompt
cannot leak.

The permission path peeks rather than consumes, because its three buttons share one
token and each is a separate arrival. The question path consumes, because one tap is
one answer.

The limit tests assert on `permissionKeyboard` and `questionKeyboard` themselves,
not on a copy of them, since a test of a reimplementation is a test of nothing. They
use a call id taken from a live session. Reinstating the old inline form makes them
fail with the production byte counts, which is the only evidence a regression test
is worth.

## 22. The summary was the only witness

Compaction replaces the head of a session with a summary the model wrote about
itself. The discarded messages are then gone: `Compact` sets `sess.Messages` to
`[system, checkpoint, recent]`, so the head never reaches the session file.

That is correct behaviour and it has a cost nobody had measured. The summary is
the only surviving account of what happened, and there is nothing left to check it
against. "Did it keep the part that mattered" is not a hard question, it is
unfalsifiable. Every judgement about summary quality is an impression.

I tried to measure fidelity across all 51 sessions and could not. Five
compactions, all landing at message index 1, `Seq` of 117/749/160/149/125 — and
zero ground truth, because the messages that became the summaries had already been
deleted. Not a measurement that came out badly; the evidence is destroyed by the
thing being measured.

The summaries themselves look healthy. Every one has a populated
`## Relevant Files`, they compress about 13:1 (125 messages to 1,658 tokens), and
five of them cost 5,753 output tokens in total. That is consistent with the
summary working. It is just not evidence.

So the head is now archived, structured rather than pre-digested, in
`<session-file>/<session-id>.compacted.json`. Structured matters: storing the raw
messages rather than a list of files this code decided mattered keeps the archive
from baking in today's guess about what an audit will ask. The analysis can be
written later against whatever the real question turns out to be.

It is a diagnostic and never an input. `ArchiveDir` empty means no side effect,
nothing reads it back, and `buildPrompt` has no path from it to a model request.
That is the property that makes it safe to add next to something that currently
works well: a sidecar file cannot change what the agent does. A corrupt or
unreadable archive is ignored rather than fatal, because the compaction has
already succeeded by the time it is written, and losing the diagnostic is a smaller
problem than failing the turn.

Stored credential values are scrubbed on the way in. The archive is a new plaintext
file and should not become a place a secret outlives its store; what survives is
the part an audit reads, which is which tool ran, on which path, in what order. A
masked value still shows that a credential was in play.

Keeps the newest 2 entries per session, and drops an entry whole rather than
truncating it past 4 MB, because a partial head that looks whole is worse than
none.

### What was considered and rejected

A deterministic file-operation record in the summary, as Pi does. The measurements
said no. Across 51 sessions: 85 file-tool calls against 452 `bash` calls, a ratio
of 0.19, so bash does five times the file work and any extraction keyed on tool
names captures a fifth of it — and a `python3 - <<'PY'` heredoc rewriting a file
is unparseable in principle. The exposure it would guard is 7 `write` calls in
total, 0.14 per session, and those are the only unguarded mutations since
`edit_line` and `batch_edit_file` both require an `old_text` match and so fail
safely on a stale read. A path-aware permission gate was worse: 7 writes and 7
edits would ever be gated, while the permission prompt volume comes from the 452
`bash` calls, which have no path to gate.

Appending the file list to the summary was rejected on evidence too. `buildPrompt`
feeds the previous summary back inside `<prior-summary>`, so anything appended
would return to the model on the next compaction, be echoed or restructured, and
have a fresh set appended on top. It would also have replaced a `## Relevant
Files` section that asks for files *and their purpose* with a bare path list, which
is strictly less information. The summariser reasoning about the work is the part
that makes the output good.

## 23. A sign-in that finished late chose the provider

Telegram reported the hub reading `🎬 MiniMax · active` immediately after
switching to xAI, with a `✅ xAI/Grok provider activated with model grok-4.7`
sitting directly above it in the same chat. Both messages were true. The switch
happened, and something switched it back.

The log line that named it was a single contradiction:

```
minimax activate: provider=xai model=MiniMax-M3
```

MiniMax activating while xAI was active is not possible if the decision was made
at activation time, because activation reads the current provider. It is only
possible if the decision was taken *before* the xAI switch and applied *after*
it. So the decision was not a decision at all — it was a flag set when the
MiniMax device login was approved, and the provider is whatever that flag names
whenever the approval happens to be processed.

All five OAuth providers carry the same shape. Each records an owner for a
device flow, and on completion activates its provider when the sign-in asked to
switch. The flow is asynchronous by design — the person approves a code in a
browser and gets on with their task — so activation can land minutes later,
after they have switched providers on purpose. Every one of them could overwrite
a choice that had already been made and already been confirmed on screen.

### The fix

Each flow owner records `activeAtStart`, the provider selected when the sign-in
began. On completion, `flowActivationStillWanted` activates only if that is still
the selected provider:

```go
func flowActivationStillWanted(providerName string, activate bool, activeAtStart string) bool {
	if !activate {
		return false
	}
	if activeAtStart == "" {
		return true
	}
	current := defaultState.provider()
	if current == activeAtStart {
		return true
	}
	logger.Info("provider sign-in completed but not switching: " + providerName +
		" sign-in started while " + activeAtStart + " was active, and " + current +
		" has been chosen since. Sign-in stored; leaving the active provider alone.")
	return false
}
```

An empty `activeAtStart` activates, deliberately. It means the flow was not
tracked closely enough to know what was selected, and a sign-in that asked to
switch should not be silently dropped. Making that case refuse would be a
regression in the opposite direction, trading a rare wrong switch for a rare
failure to switch, and the second is worse: the credential is stored and nobody
is told.

Comparing provider ids rather than a selection counter is deliberate and
sufficient. A person who starts a sign-in, switches away, and switches back has
the provider they were going to have, so activating is the right answer, and an
epoch would suppress it.

The credential is stored either way. A superseded sign-in signs in and stops
there, and the chat is told so in wording that distinguishes the two reasons,
because they are not the same complaint:

- a sign-in that never asked to switch — a status report;
- a sign-in whose switch was superseded — which, if reported as the first, reads
  as a tap being ignored.

### Where the provider is read

`activeAtStart` is read by the caller *before* the flow starts and passed into
`track*Flow`, which does one map write and nothing else. Reading it inside
`track*Flow` was the first attempt and it was wrong in a way worth recording.

`Start` returns an id and immediately spawns the poller. The window between the
flow existing and its owner being registered is real, and it is where this
initial version put a file read, because `defaultState.provider()` goes through
`providers.active()` and `config.Store.Load()` re-reads the file on every call.
Registration went from one map write to a file read plus a map write, and
`TestFailureIsReportedWithRecovery` went from 6/6 to 2/3 failing. Capturing the
value first is both faster and more accurate, since it records the selection as
it was when the sign-in started rather than some moment after.

Codex also moved its registration to before the login menu is even built, for
the same reason, and its completion body was lifted out of the manager callback
into `deliverCodexTerminal` so the path is reachable from a test — matching the
reason the Hermes watcher was already split that way.

### The race that was not there

The completion can still arrive before its owner is registered. When it does,
`deliverCodexTerminal` finds nothing, logs `finished as succeeded with no owning
chat`, and returns. The credential is stored and the chat is told nothing: the
person watches "Waiting for you to approve the code" indefinitely, with no
failure and no confirmation.

This is not fixed, and that is a considered position rather than an oversight.

It requires the poller's first HTTP round trip to complete before the caller
performs a map write. Against the real Codex endpoint that is milliseconds of
network against microseconds of memory, and the owner's view is that sign-ins
have been completing normally, so the ordering does not invert in practice. The
narrowing above removed the only thing inside that window that could plausibly
lose it, which is the file read.

The alternative is holding a completion that arrives with no owner until one
registers. It is not a small patch. It needs held closures, a TTL, and some way
to tell "an owner is coming" from "nobody will ever claims this" — which is not
knowable at that point, because the entry point cannot register until `Start`
returns the id it is waiting for. It also needs protection against a stale
delivery firing into the wrong chat, since the held value carries the token and
the snapshot. That is a new mechanism with its own failure modes, introduced to
close a race nobody has observed.

The log line above is the trigger. If a login succeeds and a chat goes silent,
that line is the evidence, and the holding mechanism earns its keep at that
point. It is recorded here as a decision, not as a backlog item.

### A test that manufactured the race

The reason this was investigated at all is that `TestFailureIsReportedWithRecovery`
became flaky, and the first reading of that was a production race. It was not.

The test set the stub to `denied` *before* `authMgr.Start()`. `watch` polls
before it sleeps, so the first poll was already terminal, the completion fired
immediately, and it raced the `trackCodexFlow` that follows `Start` — arriving to
find no owner. Its three sibling tests all set the stub state after tracking, so
their first poll returns `pending` and they are deterministic. Only this one did
not.

That ordering is not one a person can produce. The code is not shown to anyone
until the entry point has registered an owner and posted it, so nobody can deny
a code before the registration that owns it. A local `httptest` server answers in
microseconds and won the race often enough to fail the suite; the real endpoint
is milliseconds of network and never behaves that way.

The lesson is the part worth keeping. A stub is faster than the thing it stands
in for, and the gap is not neutral — it inverts ordering assumptions. A test that
loses a race against an in-memory server is very often reporting the stub's
speed, not a defect, and the way to tell is whether the ordering it depends on is
one the real system can produce. Here it could not: you cannot deny a code you
have not been shown.

Moving the `denied.Store(true)` after the registration leaves the test at about
0.25s and 10/10, against a 15s timeout when it lost.

### What was considered and rejected

Buffering a completion until an owner registers, as above. Rejected on the
grounds that the race is unobserved, the fix introduces a stale-delivery failure
mode that is worse than the one it removes, and the evidence for the race came
from a stub that is faster than production by design.

Comparing against a monotonically increasing selection counter instead of the
provider id. It reads as more precise and is not: switching away and back is a
person returning to the provider they wanted, and a counter would suppress a
switch that is wanted.

Suppressing the activation entirely when a flow is unowned, so the chat is never
left silent. Rejected because it does not address this case at all — an unowned
completion has no chat to be silent *to* — and it would break the documented
behaviour that a login started outside any chat stays quiet.

### Verifying it

The regression is driven end to end through the real completion path, not
through the guard alone, and asserts the surviving provider rather than a
boolean: a MiniMax sign-in is tracked while MiniMax is selected, xAI is selected
while it is pending, and the completion must leave xAI active. The same sequence
is run for all five providers, and the guard's four cases are pinned separately.

Each was confirmed to fail with the guard neutered and pass with it restored, so
the tests are known to be testing the fix rather than passing beside it. The
"still switches" cases are kept for the same reason: without them, a fix that
simply refused every activation would satisfy the regression test and be wrong.

Live confirmation is a single line from the running bot, after the restart:
`ceraa: xai model=grok-4.7 host=api.x.ai` — an xAI task served on xAI.

### The box cannot afford the race detector

`go test -race` compiles a second, instrumented copy of everything. On this host
it exhausted available memory and pinned both cores, and the tool call was
killed. The host runs the live bot, so the working set is not ours to spend; a
build that competes with the bot for memory is a way to lose the bot, not just
the build.

It was not run. The concurrency under test is `sync.Map` for owner storage and a
plain read outside the registration window, and the ordering that mattered is now
covered by a deterministic test rather than by instrumentation. If it is wanted,
it belongs on a quiet host, not alongside the thing it is meant to protect.

## 24. A vendor's signed API is a reverse-engineering project wearing a library's clothes

Adding Qoder as a subscription provider started as ordinary auth work and turned
into the largest single investigation in this file. The auth half completed. The
inference half is blocked, and the blocker is worth writing down precisely so
nobody re-derives it.

**What works.** The device-authorization flow is fully proven. Login is a browser
approval at `https://qoder.com/device/selectAccounts` carrying a PKCE
`S256` challenge, and the CLI polls `GET /api/v1/deviceToken/poll`. Pending is
HTTP `404`, not `202` or a JSON body, which is the detail that makes a naive
client think it failed. Success returns a string `token` in a JSON object. A
refresh token is issued and stored. `GET /api/v1/userinfo` accepts the bearer and
returns the account. The client id `e883ade2-e6e3-4d6d-adf7-f92ceff5fdcb` is the
one a working approval presents; the other id in the bundle does not complete a
login. This is all in `internal/qoderauth` and gated behind `CERAA_LIVE_QODER=1`
so it never runs in CI.

`CERAA_PROBE_HOME` overrides the test's credential store, so a token obtained for
a probe survives the test process. Without it the store is a `t.TempDir()` that
vanishes, and every probe needed a fresh browser approval. The default stays a
temp dir: a real token must never land in the working tree by accident.

**What does not work.** Inference needs a request signature, and a valid bearer is
not sufficient. A direct `POST` to
`/algo/api/v2/service/pro/sse/agent_chat_generation` with a good token, the right
headers and a body the server parses returns:

    200 text/event-stream
    data: {"code":"101","message":"Signature invalid"}

The `200` is the SSE channel opening. The `101` is the actual answer. A signature
is computed per request and the key is compiled into a WebAssembly module.

**The signature is not optional and not per-auth-method.** The request builder
attaches `.withSignature("auth")` independently of which bearer kind is in play,
and every `endpoint("inference")` and `endpoint("openapi")` call carries it:
`models.list`, `webSearch.search`, `chatLike`, `inference.queue.*`,
`inference.videos.*`, BYOK `check`. There is a second auth type, `.withSignature("sign")`,
used by `getRegionEndpointsV3` and `codeStatistics.track`, and an unsigned
`withRawBearerToken()` on `getRegionEndpointsV5`. So the signer is on
essentially every real call, and swapping a device token for a PAT or a
service-account key would not avoid it. The bearer kinds are handled separately in
`applyBearer`; the signature is a different mechanism entirely.

**Where the key lives.** The signer is `qoder_auth_wasm_bg.wasm`, a Rust/wbindgen
module. Its exports name the roles: `QoderContext` (with
`qodercontext_prepareRequest`), `ProfileEncryptor`, `credential_storage_encrypt`,
`credential_storage_decrypt`, `build_httpdns_url`. It is called as
`signer({endpoint, path, method, authType, body, headers})` and returns
`{url, headers, body}`, so it rewrites the request rather than only adding a
header. The signer receives **no key**: `authType` is `"auth"` or `"sign"` and
nothing else. The key is therefore compiled into the module, which means it
cannot be recovered black-box from request and response pairs. A black-box
approach fails here in a way that is not obvious until you try it.

**The same finding, elsewhere in the bundle, is a decoy.** A plain-JS
`AuthManager.generateSignature` does exist and is exactly
`HMAC-SHA256(hexDecode(key), message) -> hex`, next to an Aliyun HTTPDNS client
with a 300000 ms signature expiry. It is the HTTPDNS signature, not the request
auth. Reading it as the request signer is a dead end that reads as progress.

**Why the module could not be extracted.** `qodercli` is a Bun standalone
executable. The only raw `\0asm` magic in its 180 MB is the `photon` image
library, which is not the signer. None of the 3864 zstd blobs is a wasm module
either. The module is stored in Bun's asset format with a per-file encoding that
was not decoded. Memory capture, which is the obvious alternative, fails because
the decompressed module exists for a few milliseconds before compile and GC: a
partial 10347-byte module was caught once, with its code section unwritten, and
the complete one was never caught across roughly fifteen attempts over an idle
TUI, a streaming request and a tight poll at the load moment.

The honest position: extracting the module is a multi-day reverse-engineering
project on its own, before any crypto work begins. It is the only remaining
blocker for Qoder inference, and it has not been started properly.

**The pragmatic alternative exists and was not taken.** Qoder fronts models that
are available first-party with an ordinary API key: Qwen from DashScope, Kimi from
Moonshot, GLM from z.ai, DeepSeek from its own API. Route A, shelling out to the
official `qodercli`, also works today with no reverse engineering. Neither was
adopted, because the owner asked for the direct integration. That is a decision
to revisit, not a dead end, and it is recorded here so the next person does not
mistake this section for "Qoder is impossible".

**What was committed anyway.** The auth package, the seventeen-model list read
from `qodercli --list-models` (which includes routing aliases such as `Auto`, not
just model names), and the probe support. The provider is registered and
resolvable; only the signed transport is missing. The 403 is the only thing
between the current state and a working Qoder call.

## 25. A CLI is a second front end, not a second agent

`ceraa` could take a prompt and print a reply. It could not hold a conversation,
because `internal/agent.Run` built a runner, ran one turn and exited, and its
callbacks were `fmt.Print` of a bare `» toolname` line. That is a one-shot
invocation wearing the name of a CLI.

`ceraa chat` is an interactive REPL in `internal/tui` and `cmd/chat.go`. The
important decision was what *not* to build. The Telegram bridge already assembles
a complete agent: coordinator, tool registry, permission manager, memory and
skill stores, compactor, session store, provider resolution including all five
subscription transports. `internal/tui/session.go` reuses that assembly rather
than reimplementing it, so there is one agent and two front ends. A tool that
exists on only one front end is a tool the other front end walks around, which is
also why the CLI's risky-command list is a deliberate copy of the bridge's rather
than an omission.

**The rendering is monochrome on purpose.** `Palette` emits only dim and bold,
with `NO_COLOR` honoured and a piped destination forced to plain text. Colour
would encode state the glyphs already carry, and this is read for hours. The
`Palette` is a value with no state, so two of them cannot disagree about whether
colour is on.

**A line loop, not a full-screen program.** It works over SSH, it pipes to `less`,
and every line a run produced stays in the scrollback where it can be copied. A
full-screen TUI is prettier and works in none of those cases. `ceraa ask` exists
separately for the one-shot shape, writing to stdout with a plain palette so a
script can capture it without stripping escapes.

**The renderer is not a race waiting to happen.** The coordinator dispatches
tools concurrently and the spinner repaints on its own goroutine, so several
callbacks arrive at once. Every renderer method takes a mutex. The race detector
could not be used here: `CGO_ENABLED=1 go test -race` needs a C compiler and this
host has no root for `apt`, so concurrency is covered by a test that drives
callbacks from eight goroutines and asserts the footer is not interleaved. That
is weaker than `-race` and is recorded as such rather than described as a race
test.

**Two bugs the tests and a real terminal found, neither of which was a logic
error.** `slash` originally returned one bool meaning both "handled" and "end",
so `/help` fell through to the unknown-command branch and told the user to try
`/help`. And `/sessions` marked the current session by slice index, so every row
printed `(current)`. Both are the kind of thing a code review misses and a
typed command finds.

## 26. The mascot is drawn in the foreground, and getting that wrong looked like incompetence

The CLI banner needed the mascot from `mascot.PNG`. The first attempt was a
generic rounded face with two dot eyes and a straight mouth, drawn by eye. It
was not the mascot, and the wink and the lobed cloud are the entire character.

**Measure the image, do not eyeball it.** Flood-filling the black regions
enclosed by white finds the two features exactly: the open eye at x 190-356,
y 268-535, a tall oval 167 wide by 268 high, and the wink at x 412-644,
y 350-448, a wide flat shape 233 wide by 99 high. Both sit at roughly y 400, and
that shared baseline is what makes the face read as a wink rather than two eyes
looking around. Half-block characters double the vertical resolution, so fifteen
rows carry the thirty scanlines the shape needs to stay round.

**The figure and the ground were inverted, and that was the actual bug.** The
first version drew the cloud as black block characters, filling the shape. The
PNG is a white cloud on a black field and a terminal is light ink on a dark
background, so filling the shape made the cloud vanish and left only the two
voids where the eyes are. It looked like an abomination because it *was* two
holes in a black slab. Every hand-tuning pass before that was trying to make an
inverted image legible without noticing the polarity. Drawing the same shape as
ink fixes it in one step: the cloud is the ink, the eyes are the absence of ink,
and the terminal rendering matches the source instead of opposing it.

**SVGs are not an option and it is not close.** SVG is resolution-independent
vector data with no pixel dimensions, so it must be rasterized before anything can
display it. Every terminal graphics protocol that exists (kitty, iTerm2, sixel,
WezTerm) accepts raster input only. Rasterizing at startup would mean bundling a
rasterizer, depending on a kitty-capable terminal, and breaking in tmux, over
plain SSH and on Windows. Block characters are the portable answer.

**One static face, because a mascot is the same face every time.** Five states
with a per-state face swap was animation nobody asked for, and it meant five
drawings to keep in sync with the PNG. `State` remains, because the status line
and prompt marker use it to report what a run is doing, which is a different job
from drawing a face.

**A test that measured bytes, and passed on a drawing that was too big.** The
block glyphs are three-byte UTF-8, so `len()` reported every row three times too
wide. The width assertion had been green against a mascot that overran the
terminal. It now counts runes, and the eye test measures the voids rather than
looking for a glyph, because both features are now absences of ink. Asserting on
a block character was asserting the old inverted rendering.

Playwright was installed under `/tmp` with its browsers, and the eleven missing
shared libraries were extracted from Debian packages into a local sysroot,
because the host has no root for `apt`. That is what rendered and reviewed these
drawings; four rounds of visual review caught a blank cell, merged eyes, the
byte-count bug and a genuinely over-wide variant.

## 27. A binary distribution is a file download, and packaging is a product surface

The source repo is private. Someone wanted to try Ceraa anyway.

**The premise had to be corrected first.** Installing a Go binary needs no source:
`kubectl`, `docker`, `ripgrep`, `go` and `node` all install this way. Source is
involved only if the tester compiles it themselves. So a public release of
prebuilt binaries exposes no source, and the only things worth protecting are
credentials. Verified on the built artifacts: zero source paths, and the system
prompt is absent because it is read from disk rather than embedded. A Go build
does leak function names, and no linker flag can prevent it, because the runtime
needs `.gopclntab` for panic tracebacks and GC stack walks. `scripts/build.sh`
already documents this rather than implying `-s -w` hides it.

**The system prompt must ship as a file, and its absence is invisible.** Ceraa
reads `prompt/system.txt` from disk and never embeds it, on purpose: exactly one
copy, so an edit cannot be silently shadowed by a stale build. `v0.1.0` shipped
binaries only, so a fresh install fell back to a one-line identity and lost the
agent's tools guidance, edit rules and verification discipline. It starts
cleanly and behaves wrongly, which is the worst way to fail, and a tester found
it from a `ceraa version` warning.

The loader already searches the executable's own directory, so the fix needed no
rebuild: ship `prompt/system.txt` as a release asset and have `install.sh` place
it beside the binary, checksummed like everything else. `scripts/release.sh`
builds the four binaries, stages the prompt, licence and notice and writes
`SHA256SUMS` together, so the release cannot be assembled forgetting the prompt
again. Three tests guard it: the shipped prompt must equal the tree copy, the
resolution order must include the executable's directory, and a missing prompt
must be reported loudly. The prompt is not documentation and not a secret; it is
the agent's behaviour, and without it the product does not work.

**A checksum must be matched on the exact filename.** `install.sh` greps
`" $asset$"` rather than a prefix, because a prefix match would also accept an
asset named `ceraa-linux-amd64-notreally`.

**The public repo holds four files**: `LICENSE`, `NOTICE`, `README.md`,
`install.sh`. The release holds four binaries, `system.txt`, `miniapp-index.html`,
`SHA256SUMS`, and the license assets.

**`gh` device login needs a TTY, and there is a documented way to run it here.**
An earlier attempt hand-drove `gh auth login` through a pty and failed, because
`gh` blocks on a terminal capability query (`ESC]11;?`, the background-colour
request) that a synthetic pty never answers, and the one-time code never appears.
`agents-md/git-auth.md` has the answer:
`setsid -f env GH_BROWSER=true gh auth login --hostname github.com --git-protocol https --web > /tmp/gh-auth-login.log 2>&1`.
The code is in the log. This is recorded because the failure mode is misleading:
it looks like a menu the agent failed to answer, and it is not.

OAuth cannot be completed headlessly, and should not be. The device flow
requires a human at a browser precisely so no agent can self-authorize. A PAT
pasted into chat lands in the session log, which the device flow avoids.

**The active `gh` account is Auxlo-xyz now, and that is a trap.** Pushing to the
private repo needs `--user emperormk01` on the token, or the remote 404s because
the active account cannot see it. This cost a confusing failure once and will
cost it again:

    GH_TOKEN=$(gh auth token --user emperormk01) \
      git -c credential.helper='!gh auth git-credential' push origin main

## 28. A version that never moves is worse than no version

`ceraa version` printed `0.1.0` for v0.1.1, and would have printed it for every
release after. `internal/build.Version` was a `const`, and the release build
never set it, so the tag named one version and the binary named another. Nothing
failed: the installer verified checksums, the binary ran, the prompt loaded, and
the one number that was supposed to identify the build was wrong. A tester caught
it from the release notes saying `v0.1.1` next to a binary reporting `0.1.0`.

It is a `var` now, set with `-ldflags "-X ceraa/internal/build.Version=$VERSION"`,
where `VERSION` is the tag. `-X` can only write a string variable, so the change
from `const` to `var` is the fix, not a stylistic choice.

A plain `go build` from the tree now reports `0.1.0-dev`. That matters: injecting
a release version into a working build is what let every release claim to be
0.1.0 in the first place. A development build says what it is.

Two tests guard it. One asserts the version is assignable, which fails to compile
if it ever becomes a `const` again, because `-X` would silently stop working. The
other runs the built binary and compares its output to the release tag, so a
mismatch between a tag and its artifact is a test failure rather than something a
user reports.

The general lesson is the one the prompt file and this version share: the
failures in this file that cost real time are the ones that **start cleanly**.
A wrong constant, a prompt that silently degrades, a signature that returns
`200` with `101` inside it. Each of those has a test now that asserts the
agreement rather than the presence of a value.

## 29. A Mini App that could not open, and a hostname that would not stay put

The Mini App existed and worked in every test. It could not be opened, because
Telegram hands it a credential the page was not looking in, and once that was
fixed it still could not be reached, because a quick tunnel mints a new hostname
every time it starts and the place the hostname was written down does not
update.

Both faults were silent in the way that costs the most time. The first produced
a bare `unauthorized` with no application around it and a log line that said
nothing, by design. The second produced Cloudflare's 1033, which names a hostname
rather than anything that caused it. Both were found by a person tapping a
button, not by a test.

### The credential arrives in the fragment, not the query string

Telegram delivers `initData` in the URL fragment:

```
https://the-surface/?#tgWebAppData=hash=...&user=...
```

A fragment is never sent to a server, and `location.search` is empty for one. So
the page found no payload, never set its `Authorization` header, and every call
behind it was refused — including the navigation that loads the page, which the
server refused because no credential had been presented. The surface was
unreachable by the only route that could have supplied the credential.

Both halves of the code were built on the wrong assumption, which is why neither
looked wrong in review. `index.html` read `location.search` and said so in a
comment: *"It arrives in the query string because a navigation cannot carry a
header."* The first clause is a navigation carrying a header; the second is a
navigation carrying a query string, which Telegram does not do. `identify` said the
mirror of it: *"The query form exists because the first request is a page
navigation, and a navigation cannot carry a header the page has not loaded yet."*
Half of each sentence is right, and the halves that are wrong agree with each
other, so neither reads as a mistake.

The page now reads the fragment and keeps the query string as a fallback, because
`/events` genuinely needs it: an `EventSource` cannot set an `Authorization`
header, so that one request is built by hand.

### The shell has to load before it can prove who is asking

Fixing the page was not enough. `Handler` put authentication outside the mux so
that no future route could skip it — a deliberate choice, with a test named for
it — and that meant `/` was refused before the HTML existed to read its own
credential. Chicken and egg, resolved only by serving the shell without one.

The exemption is decided by asking the mux which pattern matched, not by listing
paths, so a route added later inherits the check without anyone editing
`Handler`. Two details of Go's routing had to be handled, and both were wrong in
the first attempt of the fix:

- The root is reported as `GET /{$}`, not `/`. Comparing against `/` silently
  matched nothing, which left the shell refused and looked like the fix not
  working.
- A path under `/api/` that matches no route falls through to the catch-all.
  Without a namespace guard it answered `404`, where it had answered `401`, and a
  probe learns from that which prefixes exist.

`/api/` is therefore refused even on paths that match nothing, which is what it
did before any of this. `resolveAsset` still rejects absolute paths and `..`, so
what the exemption exposes is a directory of static files holding no data.

### Why the request that was refused is not logged

```go
if !errors.Is(err, ErrMissingInitData) {
    warn("Mini App request refused: " + err.Error())
}
```

A missing fragment is not logged, and the surface is on the public internet. Any
scanner or crawler that finds the tunnel URL would otherwise fill the log. The
cost is that the single most common failure produces no trace at all, and it is
the reason this took as long as it did. A forged payload *is* logged, which is how
verification was confirmed to be running rather than short-circuiting.

### A hostname that changes every start

A quick tunnel is handed a random hostname per start. The surface was on-demand,
so every restart killed the tunnel, left the menu button naming the dead one, and
produced 1033 on the next tap. Force-stopping Telegram does not help, because the
client was correct and the hostname genuinely did not resolve.

BotFather is where a Mini App URL normally lives, and it is the wrong home for
this one: it is a static field with no way to be told the new value. The menu
button is the one surface Telegram lets the bot rewrite, so `setChatMenuButton` is
called whenever an address is published, from both the command and the boot path.

On-demand opening was then the remaining half of the fault. With the surface off
after a restart, the button names a tunnel that died with the previous process,
and the watchdog deliberately refuses to open one unasked.

### The surface is now on unless it is turned off

The last step inverted the default. `Enabled` and `TunnelEnabled` read as explicit
truthy lists, so a bot token on its own produced no Mini App at all and `/web` was
the only way in. That is a working surface nobody configures, so both now default
to on and the recognised values are the ways of saying no:

```go
switch strings.ToLower(strings.TrimSpace(envs.Get("MINIAPP"))) {
case "0", "false", "no", "off", "none", "disabled":
    return false
default:
    return true
}
```

The comment that stood there said a typo in a variable that opens a port must land
on closed. That was right for the old default and is deliberately given up here:
an unrecognised value now opens the port, and the test says so in a case so the
trade cannot be rediscovered by surprise. `CERAA_MINIAPP=0` with
`CERAA_MINIAPP_TUNNEL=0` is how a host publishes nothing.

Two things were wrong in the README the moment this changed and had to change with
it, which is the useful signal: it claimed "no inbound port" in the summary and
again in the container section. Both now describe loopback-only binding with the
tunnel as the way out, and name the two variables that stop it.

That trade is worth stating plainly. A port and a tunnel come up unattended at
agent with `bash` and a credential store. What holds it is loopback-only binding,
`initData` verified on every request against the bot token, and an exact user-id
match — none of which changed, and all of which were there when the choice was
made.

### StartTunnel was a trap, and it is still there

The watchdog needed to know a client had died, and nothing could tell it. `done`
closes when the child is reaped, but nothing exposed that, and `StartTunnel`
answered with a recorded origin whenever a tunnel existed:

```go
if s.tunnel != nil {
    return s.tunnel.Origin(), nil
}
```

So a dead tunnel keeps handing back a hostname that resolves nowhere. Anything
that trusted `TunnelAddress()` was advertising a corpse with no error anywhere.

`Tunnel.Gone()` reports the state, `Server.TunnelGone()` is the cheap predicate,
and `EnsureTunnel()` returns an origin only if something is still serving it.
`StartTunnel` is deliberately unchanged — other callers depend on it, and the new
test states its behaviour as a fact rather than pretending otherwise, skipping if
that ever changes.

The watchdog itself ticks every two minutes, replaces a dead client, and moves
the button if the origin moved. It does not message the chat: a repair that sent
a message every few minutes would be worse than the fault it fixes.

### The race that was introduced doing it

The first version passed the published address as a `*string` to a goroutine with
no lock, while the command path wrote it from its own. That is a data race, not a
stale value, and it would have shown up as the watchdog republishing the button
forever — a quieter version of the fault it exists to repair. The state is
package level behind `miniAppPublishedOrigin` and `noteMiniAppPublished`, guarded
by the same mutex that makes "exactly one surface" true across both paths that
can open one. Confirmed with `go test -race`.

### A gap that is still open

`handleWebShare` routes both branches through `publishMiniAppAddress`, and the
tests cover that helper rather than the routing. Reverting the call in
`commands.go` leaves the suite green; that was checked rather than assumed.
Closing it needs a `miniAppSurface` interface, because there is no way to
construct a `*miniapp.Server` carrying a tunnel address from another package.
Worth more than the churn it looks like, and not yet done.

### Two tests that fail only because the bot is running

`TestStartTunnelReportsWhyThereIsNoClient` and
`TestStartTunnelRefusesAfterTheSurfaceIsClosed` bind `127.0.0.1:8787`, which is
`listenAddress` — the same port the running surface holds. They fail identically
on a clean tree, so they are not caused by anything here, but they do mean the
package cannot be tested while the bot is up. Giving those two an ephemeral port
would fix it.

### What was considered and rejected

**A named tunnel** with a stable hostname, `ceraa.example.com`. The correct answer
if this becomes a surface someone relies on daily, and rejected only because it
needs a Cloudflare account and a domain. The watchdog makes a changing hostname
survivable; it does not stop it changing.

**Enumerating the public paths** in `Handler` instead of matching the pattern.
Simpler to read, and it is the arrangement that lets a route added later sit
outside the check without anybody noticing, which is the failure the original
design was written to prevent.

**Serving the assets from the process.** The shell is on disk so the UI can be
edited without a rebuild, and `build.sh` asserts there is no `//go:embed`
anywhere in the tree so the system prompt is absent from both plain and stripped
builds. Embedding the HTML would have satisfied one of those and broken the other.

**Repairing the button from the chat.** Asking the user to re-run `/web` whenever
the tunnel moved was simpler, and it is the failure this whole section is about.

## 30. One message per thought, per tool call, and per answer fragment

The renderer shipped one message per run. The thought rode in front of the answer
inside it, every tool call was a line in a list inside that, and the list was
truncated to six lines. It produced a transcript nobody could read, and it did so
while every test was green, because each individual rule was defensible.

The reference is `grinev/opencode-telegram-bot`, which holds one message per
streamer: `thinkingStreamer` is its own `ResponseStreamer`, `toolCallStreamer` its
own `ToolCallStreamer`, and the assistant response a third. Each owns its message
id, and `toolCallStreamer.breakSession("thinking_started")` runs when thinking
starts precisely so the two never share one. Inside the tool streamer,
`syncMessages` maps entry *index* to message id, so an entry is a message rather
than a line in one.

Porting that produced five defects, and every one of them was visible in a
screenshot before it was visible in a log.

**A message created to hold nothing.** The assistant message was created at run
start carrying a bare cursor, so that the reply keyboard could be attached before
the run produced anything. Every run therefore opened with an empty bubble. It is
now created on the first reasoning, the first content, or the final answer, and it
seeds with the text that triggered it. A run that produces nothing gets no bubble.

**A rule that outlived the reason for it.** `tool()` cleared `streamContent` on
every tool event, which was correct while the trail rode in front of the answer in
one message and a tool result ended the prose paragraph. Once the trail had its own
message, clearing it dropped the answer the reader was watching to a bare cursor
for as long as a tool ran.

**The fix that was itself the bug.** `markReasoningOnly` folds text back into the
thought, and its first version kept `messageID` while doing so. The next content
delta then landed on a message whose text had just moved, which is the overwrite it
was written to prevent. It releases the message.

**A rate limit applied to the wrong thing.** Message creation was gated behind the
same 300ms floor that paces redraws. A thinking block arriving inside that window
accumulated text onto a thought with no message to show it on, so two of three
blocks never appeared. Creating a message is never rate limited; the floor only
paces a message that already exists.

**A classification that could not be done from the data.** Atria puts its reasoning
on the `content` channel when no reasoning level is requested, recorded in the run
log as `reasoning=""`. Both channels then carried the same text and the thinking
was shown twice, once in the thought and once in a bubble meant for the answer.
Matching the seam between the channels does not work: they interleave and the split
lands mid-word, so there is nothing to match on, and guessing filed real answers as
reasoning. The coordinator can tell, because a step with no tool call is the answer
by its own definition, so `OnStepReasoningOnly` reports the boundary.

### The cursor was masking a no-op edit

The preview carried a trailing block cursor. Telegram already draws a typing
indicator on the bot's own message, so it was a second cursor, and a run that ended
without publishing left it standing as a stray glyph on a line of its own.

Removing it exposed a latent fault that had been invisible for the life of the
feature: the message is created carrying the answer and then immediately edited
with byte-identical text, which Telegram answers "message is not modified". The
cursor had been the only thing making the two differ. The creation is now recorded
as delivered, and `publishRichMessage` skips an edit the message already shows.

### A port conflict I wrote up as a fact about the world

`go test ./internal/miniapp` binds 8787, and the running service binds 8787, so two
tests failed whenever the bot was up. I stopped the service to get a green suite,
twice, and the second time without saying so. Then I recorded the collision in
AGENTS.md as an environment fact, which made it true for whoever read it next.

The fixture left its bind address empty, so `Start()` fell through to the default
port. That is a test defect. It now binds port 0 and the kernel assigns a free port.
The suite is green with the service running, which is the only arrangement in which
a green suite means anything.

### What was considered and rejected

**Reusing one message per run and formatting it better.** Much smaller, and it keeps
one answer bubble instead of several. Rejected because it cannot show what the model
said between tool calls without overwriting, which is the defect it was meant to
fix.

**Deciding reasoning from the delta text.** Rejected above: no seam exists to match.

**One message per tool *name* rather than per call.** The reference splits out
`todowrite` and nothing else, so a run with twenty bash calls still produces one
message. One message per call is what the reader asked for and what the entry-index
mapping gives.

## 31. The correct credential, overridden by the wrong one

OpenCode answered `401 ... Invalid credential` on every Telegram request, while the
same 67-character key succeeded in a direct request built by the same transport,
the same headers, the same model and the same session id. Nothing about the request
was wrong. The key it carried was wrong.

`activeProviderConfig` starts from `cfg.LLM` and overlays the selected provider
profile field by field, which is what makes a partial profile keep the base values.
The OpenCode profile carried a URL, a model and a subscription, and no `api_key`.
An unset field keeps the base value, so the profile inherited the base provider's
generic key: a 36-character credential belonging to a different provider entirely.

`opencodeauth.CredentialFor` prefers a non-empty profile key and falls back to the
dedicated encrypted `ceraa_opencode` record. That precedence is correct, and it is
exactly what made the bug invisible. The valid credential was present, loaded, and
readable in a fresh process the whole time. It was simply never selected, because a
foreign key was sitting in the slot the fallback owns.

### The log line that named the culprit

Every hypothesis I had was wrong, and I had three of them: a stale daemon that had
not reloaded the encrypted record, a missing credential, a malformed request. The
daemon had restarted and loaded the record. The record was readable. The request was
correct.

What settled it was one log line at the resolver, added before the fix and kept
after it:

```go
logger.Info(fmt.Sprintf("opencode credential resolved source=%s %s", source, credentialDebugTag(credential.APIKey)))
```

`credentialDebugTag` reports only the length and the first four bytes of a SHA-256
digest. That is enough to answer the only question that matters here, which is
whether the value about to leave the process is the value that was stored:

```
opencode credential resolved source=profile len=36 sha256=2ebe3122
```

`source=profile` and `len=36` when the encrypted record holds 67 characters. The bug
was visible in the log before it was visible in the code, and it would have been
visible in the code if I had read the merge instead of the resolver.

### The fix

OpenCode credentials have their own encrypted namespace, so the generic base key is
not a fallback for them:

```go
if profile.APIKey != "" {
    result.APIKey = profile.APIKey
} else if providerID == "opencode" {
    // OpenCode credentials have their own encrypted namespace. Do not inherit
    // the generic base-provider key, which CredentialFor would prefer.
    result.APIKey = ""
}
```

The comment names the consequence rather than the instruction. A future reader who
removes the branch sees that the field they are restoring is one another provider's
credential, and that the preference in `CredentialFor` will choose it.

After the fix the same request resolves correctly and the run completes, with the
cache behaving the way it does for every other provider:

```
opencode credential resolved source=ceraa_opencode len=67 sha256=0d9db657
cache req=2 input=48118 cached=46907 hit=97.5%
```

### What was considered and rejected

**Restarting the daemon harder, or waiting longer.** The daemon had already been
restarted and had already loaded the record. Another restart would have produced the
same failure and a plausible-sounding explanation.

**Logging the credential, or a prefix of it, to compare values.** A logged key is a
leaked key, and a logged prefix is a leaked prefix. Length plus a digest answers the
question without making the log worth reading.

**Treating the log line as temporary and removing it once the cause was found.**
Rejected: the whole diagnosis took hours because no log said which credential was in
use. The line is the instrument, and it costs nothing at rest.

### What generalises

A credential that resolves correctly in a fresh process has not been proven to reach
the transport. Somewhere between the store and the HTTP request there is a merge, and
the merge is where a foreign value can arrive wearing the right field name.

When a provider reports an invalid credential and a direct request with the same key
succeeds, do not re-verify the key. Log which value the resolver chose, and compare
it to the one you meant to choose. The bug was never the credential.
