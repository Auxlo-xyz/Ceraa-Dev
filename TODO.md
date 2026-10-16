# TODO

Standing plan. Ordered by measured value, not by how interesting the idea is.
Every number here came out of the 51 sessions on disk, not from documentation.

Status legend: **DONE** shipped · **NEXT** ready to build · **SPEC** designed, not
started · **REJECTED** measured, not worth it

---

## 0. Shipped this session

### Binary hardening — build flags · DONE

`scripts/build.sh` is now the only build path. The supervisor never built the
binary, so every deploy used a bare `go build` and shipped fully unstripped.

Measured on the real binary, before → after:

| Leak | Before | After |
|---|---|---|
| binary size | 30,760,928 | 21,827,847 |
| symbols (`go tool nm`) | 28,344 | 0 (no symbol section) |
| DWARF line entries | 30,743 | 0 |
| `/workspace/ceraa` source paths | 107 | 0 |
| `vcs.*` commit hash + timestamp | present | 0 |

Flags: `-trimpath -buildvcs=false -ldflags="-s -w"`. Panic tracebacks and pprof
keep working.

**What this does not do, so it is not oversold:** `-s -w` does not hide function
names. The Go runtime needs `.gopclntab` for panic tracebacks and GC stack walks, so
the names survive in every build and no linker flag removes them. Measured on the
shipped binary: **23,652 functions remain recoverable, 1,456 of them named
`ceraa/*`**. That is the real residual exposure.

**The system prompt is not in the binary, and never was.** `internal/prompt` reads
`prompt/system.txt` from disk at runtime and there is no `go:embed` anywhere in the
tree. Checked against both a plain and a stripped build: the full prompt, and a
single 90-character passage of it, is absent from both. A research report claimed
it was embedded verbatim at a fixed offset; that was wrong, and the correction is
recorded here rather than quietly dropped.

---

## 1. Browser tool · DONE (aliases) / obscura deferred

### Status: it already works. Do not rewrite it.

Probed live against real Chromium at `/opt/google/chrome/chrome`:

```
OK   open        47 chars
OK   text      1301 chars
OK   screenshot  83 chars -> browser-shots/shot-20260929-085618.png
```

The 19 historical failures were one real bug since fixed (`default:` in
`operation.go` now dispatches unknown types to the runner; it used to be a
hardcoded list) plus 18 cases of the model guessing argument names wrong.

### The actual problem: argument discoverability

The model writes `action: "script"` (the real name is `eval`) and passes
`full_page` to `html` (which takes `selector, wait_ms`). Each guess costs a turn
and produces an error the model has to read and correct. The error messages are
already good — they enumerate valid actions — so the fix belongs in the schema,
not the error text.

**DONE:** the dominant failure was a name collision, not a comprehension problem.
The JavaScript action is `eval` but its argument is `script`, so a model wrote
`action=script` and was told the action did not exist. `browserActionAlias` now
accepts `script` and `js` for `eval`, removing the collision at its source.
Verified live against real Chromium: `action=script` -> `eval` -> "Example Domain".

Misspelling an action is still rejected on purpose — a rejected name tells the
model it guessed wrong, a silently accepted one hides it — and the alias does not
loosen the per-action argument check.

**Second bug, found in production later and fixed.** Screenshot, text, html, click
and type all failed with `context canceled` against a browser that `open` and
`eval` handled fine, so the agent concluded screenshots were unsupported and routed
around it to headless Chrome over bash. Cause: `Navigate` rebinds `d.page` to its
own context and stores the result, and the operation layer then cancels that
context with `defer tcancel()` when the call returns. `d.page` was left bound to
a dead context, so every action that used it directly failed for the rest of the
browser's life. `eval` survived only because it rebinds too, which is exactly why
the failure looked selective. Every action now goes through one `actionPage(ctx)`
helper. The test reproduces the operation layer's own sequence, because a test
using `context.Background()` for the open does not poison anything and passes
against broken code.

**Not done: `oneOf` in the schema.** Expressing the action/argument mapping as
JSON Schema structure rather than prose is the untried approach, and the earlier
prose attempt failed 14 times in a row. It is not shipped because provider support
for `oneOf` could not be verified without credentials, and a schema a provider
rejects would take out a tool that has a 19/19 broken history. Deliberately
unverified rather than assumed.

### Engine decision: keep Chromium

Researched both candidates (cloned: `/tmp/opencode/lightpanda`,
`/tmp/opencode/obscura-h4ckf0r0day`).

**lightpanda — REJECTED as a drop-in.** AGPL-3.0 (legal review for a server
deployment), 164 CDP methods but two disqualifiers: `Page.captureScreenshot`
returns a **text-only placeholder** PNG, and there is **no layout engine**, so
`getBoundingClientRect` is simulated from DOM depth and clicks land at wrong
coordinates. Also one target per CDP connection and one browser context per
process. Viable only as an optional fast path for text/markdown extraction.

**obscura — VIABLE, but not yet worth switching.** Apache-2.0, real rasterised
screenshots, a 69,794-line layout engine, multi-tab, many pages per connection —
strictly better than lightpanda on every disqualifier, and a stock CDP client
drives it. Against swapping: 5 months old, 56 open issues including
`getBoundingClientRect` placeholders on non-`<html>` elements (#1102) and flexbox
auto-sizing collapse (#1050), and a shipped SIGSEGV in v0.2.2 (#1012) with no
fixed release. Long-tail CSS diverges from Chromium, so it is not a rendering
reference.

**SPEC:** if deployment weight becomes the constraint (operators without a Chrome
install), add obscura as a *selectable* engine behind a capability check that
refuses screenshot/layout/multi-tab requests and falls back to Chromium. Keep
Chromium as the default. Never treat obscura as Chromium-equivalent.

---

## 2. Subagent tool · DONE

Target: at most **5 concurrent** subagents, depth 1, with context management that
does not multiply the bill.

### Why the design is what it is

Ceraa's cost is 99.6% input, and 92% of that is tool output. Two consequences
drive every decision below.

- A subagent inherits a **cold cache**. The steady-state hit rate on xAI is 93.9%
  overall and 99.8% on the most recent run, so a new session pays the full prompt
  once. Parallel subagents multiply that cold turn, which is the expensive tier.
- **Never fork the parent transcript.** A subagent that inherits 118k tokens pays
  for all of them on turn one, for a subtask that needs three files. A written
  brief is the single biggest lever, and it is free.

### Mechanism, from opencode (cloned `/tmp/opencode/opencode`)

- A subagent gets a **fresh context**: only the prompt is sent, the parent history
  is not copied. `task.ts:201-212`, and its own task.txt says so.
- `task_id` *is* the child session id and doubles as the **resume handle** —
  resuming keeps the child's cache warm. This is a cost feature, not just UX.
- Result is **the last text part of the child's final assistant message**
  (`task.ts:224`), wrapped for the parent as
  `<task id="..." state="completed"><task_result>…</task_result></task>`.
- Depth limit default 1, enforced by walking the `parentID` chain (`task.ts:104-117`).
- `deriveSubagentSessionPermission`: child inherits parent deny +
  external_directory rules, and gets `task`/`todowrite` denied unless the
  subagent declares them. This is what stops exponential blowup.
- Note opencode has **no agent named `sub`** — `subagent_type` is a `task` tool
  parameter, and what makes an agent invocable is `mode: "subagent"`.
- Note opencode has **no concurrency cap**. That is the gap to close.

### Mechanism, from omp (`/tmp/opencode/omp`)

Take the graduated budget, not a hard cap (`packages/coding-agent/src/task/executor.ts:143`):

- `SOFT_REQUEST_BUDGET`: `scout: 100, sonic: 100, default: 200` — **ceilings**.
- Crossing it injects a steering notice telling the agent to wrap up.
- At **1.5×** the free-running turn is stopped and the agent is driven to one
  forced final `yield`, so partial findings come back as a real report.
- Only if it refuses to yield within `BUDGET_STOP_GRACE_REQUESTS` (5) more
  requests is it hard-aborted.
- Config may only *lower* a budget, never raise it above the ceiling.

A hard cap discards work. A forced yield returns partial results at bounded cost.
This replaces the "hard step ceiling" idea from the earlier design discussion.

### Built

`harness/tool/task.go` (the tool, its guards and the budget), `internal/telegram/
subagent.go` (the factory that builds children), `Registry.Remove`, and
`RunnerConfig.MaxRequests` with graduated enforcement in the run loop.

Two bugs the tests caught, both of which would have been invisible in use:

- The concurrency ceiling **did not work at all**. `acquire()` wrote to
  `t.live[""]` — a constant key — so every child overwrote the previous one and
  `len(live)` was always 1. The limit of five was never enforced.
- Slots **leaked forever**. `slot, slotErr := t.acquire()` inside an `else` block
  declared a new `slot`, shadowing the outer one, so the release at the end of
  `run` was handed `""`. Every finished child leaked its slot, and the ceiling
  would ratchet down for the rest of the session.

Budget enforcement is in the coordinator's loop rather than the tool, because that
is the only place that sees turns taken after compaction and goal continuations —
the same reason `goalContinuations < 100` lives there.

### Spec

| Control | Value | Why |
|---|---|---|
| max concurrent | **5** | user's cap. Note `max_concurrent_tools` (default 8) already exists and is applied via `opMgr.SetConcurrencyLimit` (`runner.go:231`), so build on that rather than inventing a limit |
| depth | 1 | no nested subagents; a subagent cannot spawn one |
| child permissions | deny `task` unless declared | no exponential blowup |
| soft request budget | graduated, forced yield at 1.5× | omp's design, above |
| wall-clock cap on background | required | backgrounding makes cost *worse*: spend continues after the user stops watching |
| context | **written brief, never a fork** | biggest single saving |
| per-subagent usage | into `TypeTokens`/`TypeCost` with a subagent label | otherwise a cheap fan-out and an expensive one look identical |

Reuse what already exists: `goal.TokenBudget`/`TokensUsed` is enforced as a fence
in the goal-continuation loop (the final-answer branch of
`harness/coordinator/runner.go`): exhausting the budget sets the goal `paused`
and stops the loop, rather than failing the run. This is new — before it, the
counters were written on every continuation and read by nothing, so the only
ceiling was the continuation count. Do not build a parallel budget mechanism.

Background mode: opencode gates it behind `OPENCODE_EXPERIMENTAL_BACKGROUND_SUBAGENTS`
and strips `background` from the exposed schema when off. Worth copying — a
capability the model cannot see is a capability it cannot misuse.

---

## 3. opencode sub-use · SPEC

**Mechanism, not API.** Explicitly not the opencode zen/gateway API — this is
about how the opencode CLI structures delegation, so Ceraa can adopt the same
shape.

What adopting it means in Ceraa, with no coupling to opencode types:

1. Declare named subagents, each with its own system prompt, model, and
   permissions. Ceraa's analogue of `mode: "subagent"`.
2. Expose one `task`-style tool whose parameter is the target subagent name.
3. On call: create a child session keyed by parent id, hand it **only the
   prompt**, return the child's final text in a tagged envelope carrying the
   child id.
4. Enforce nesting depth from config, default 1.
5. Deny `task` in the child by default so recursion is opt-in.

Verbatim reference config (from `packages/web/src/content/docs/agents.mdx:152-184`):

```json
{
  "agent": {
    "code-reviewer": {
      "description": "Reviews code for best practices and potential issues",
      "mode": "subagent",
      "model": "anthropic/claude-sonnet-4-20250514",
      "prompt": "You are a code reviewer. Focus on security, performance, and maintainability.",
      "permission": { "edit": "deny" }
    }
  }
}
```

Per-agent fields available: `model`, `variant`, `temperature`, `top_p`, `prompt`,
`description`, `mode`, `hidden`, `steps`, `permission`. `steps` is the per-agent
iteration cap (default Infinity in opencode — we should not copy that default).

`hidden: true` removes an agent from the `@` menu but it stays callable by the
model. Useful for keeping a tool surface small without removing capability.

---

## 4. Binary protection · Tier 0 + Tier 3 DONE, garble declined

**This is deterrence, not protection.** Anything that runs on an attacker's
machine can be traced, emulated, or observed. For a self-hosted binary the
operators already hold root on, "prevent extraction" is not available.

### Tier 0 — DONE

`-trimpath -buildvcs=false -ldflags="-s -w"`. Free, safe, verified above. The
commit hash was the urgent one: it names the exact source state, so a leaked repo
makes binary and source diff trivially.

### Stamp a real version in buildinfo · NEXT

Measured on `bin/ceraa` (21,893,383 bytes, `go version -m`): `mod ceraa (devel)`,
no `vcs.*`. `ceraa version` already prints `0.1.0` from `internal/build.Version`,
but that const never appears in buildinfo. Provenance of a found copy is weaker
than the notice claims: `go version -m` cannot name the release.

Do both, they are different surfaces:

- **`ceraa version` / `internal/build.Version`:** `-ldflags="-X ceraa/internal/build.Version=${VERSION}"`.
  `-X` cannot assign to a const, so `Version` has to become a `var` defaulting to
  `"0.1.0"`. `scripts/build.sh` injects the release version. Owner/Notice stay const.
- **`go version -m` module line:** a local `go build` always reports `(devel)`.
  That is the toolchain, not a missing flag. Do **not** turn `-buildvcs` back on
  to fill it — that reintroduces `vcs.revision`, which Tier 0 removed on purpose.
  A real `mod ceraa v0.1.0` only appears if the release is built with
  `go install <modulepath>@v0.1.0` from a tagged clone, not `go build` in the
  working tree.

Verify with `go version -m bin/ceraa` and `ceraa version` on the same artifact.
The two must agree.

### Tier 2 — the prompt · ALREADY DONE

There is nothing to do. The prompt is compiled into the binary from
`prompt/system.txt`. There is no runtime prompt override because Ceraa's
performance depends on one controlled prompt being used consistently. Prompt
changes require a rebuild and release.

The remaining Tier 2 idea, fetching it from a server expanded from a compact seed,
is a licence/metering feature rather than a protection one, and is not worth doing
for its own sake.

### Tier 3 — DONE: PolyForm Noncommercial licence, notice, and an in-binary terms line

There was **no licence, no notice and no copyright anywhere in the tree**. This
tier existed only as a paragraph of intent.

- `LICENSE` — the PolyForm Noncommercial License 1.0.0, with the required Ceraa copyright notice.
- `NOTICE` — short form, shipped beside the binary.
- `internal/build` — version, owner, notice and licence line, compiled in and
  printed by `ceraa version`.
- `scripts/build.sh` copies LICENSE and NOTICE next to the binary.

**Both channels, because they fail differently.** A file beside the executable is
lost the moment someone copies the single binary, which is the thing that actually
gets redistributed. The compiled-in notice travels with it and can only be removed
by someone who has the source. Neither is meant to be unremovable: the string is
evidential, fixing what the terms were in the artifact someone is holding, which is
what a takedown or a dispute turns on.

---

## What an attacker actually recovers from the shipped binary

Measured by attacking it, not by reading the build flags. `strings` and
`debug/gosym` on `bin/ceraa` built by `scripts/build.sh`.

**Not recoverable:** the system prompt (absent — it is read from disk, and there is
no `go:embed` in the tree), DWARF debug info, `.symtab`, the build info and VCS
commit, absolute source paths.

**Recoverable with no tooling at all** — a plain `strings` sweep:

| Recovered | Count | Why it matters |
|---|---|---|
| `ceraa/` package and function names | 1,912 strings | the whole package structure |
| Provider endpoints | 20 | `auth.openai.com/api/accounts/deviceauth/token`, `api.workos.com/user_management/*`, `api.x.ai/v1`, `api.cline.bot/api/v1/auth/*`, `api.minimax.io/anthropic`, `agent.minimax.io/mavis/api/v1/llm/v1`, `api.telegram.org/bot` |
| Internal secret names | many | `ceraa_xai_xai`, `ceraa_cline_account`, `ceraa_minimax_code_challenge`, `codex_access_token` |
| Environment variable names | — | `CERAA_RUN_TIMEOUT`, `PROMPT_CACHE_TTL`, `MODEL_CATALOG_URL` |
| Internal command and callback vocabulary | — | `subagent_type`, `provider:minimax`, `compaction_level`, `provider_profiles`, `search:prompt`, `worktree:list` |
| Error-message fragments | — | `read pid file`, `write config`, `encode config`, `session store`, `memory/AGENTS.md`, `git reset --hard` |
| CDP method names and Chrome flags | — | from go-rod: `Page.navigate`, `Browser.close`, `--disable-gpu`, `google-chrome`, `user-data-dir` |
| Config file names | — | `evaluations.json`, `bridge-state.json`, `result.tmp-*` |

**Recoverable with `debug/gosym`:** 23,652 functions, **1,456 named `ceraa/*`**.

**Recoverable and least removable:** 219 reflect type names such as
`ceraa/harness/coordinator.New` and `ceraa/harness/compaction.EstimateTokens`.
`-s -w` does not touch these, and the runtime needs them for type assertions.

So the honest position is that the binary is **structurally very legible** and the
prompt is the one thing genuinely absent from it. An earlier claim in this file
that obfuscation buys little because the prompt is plaintext was wrong on the
premise and right on the conclusion: garble would help here for the *identifiers,
literals and endpoints*, which is most of what is recoverable.

### Tier 1 — garble: EVALUATED, NOT ADOPTED

Decided against. Recorded here with the numbers so the question is settled rather
than re-asked.

What garble would have done, read from its own README and source: wrap the
compiler and linker to replace identifiers and package paths with base64 hashes,
replace source positions with hashed filenames, remove build/module/debug info,
and with `-literals` rewrite string literals into computed expressions.

**Its measured ceiling on this binary:**

| Class | Count | garble |
|---|---|---|
| unexported `ceraa/` identifiers | 754 | would hash |
| **exported identifiers** | **219** | **cannot touch** — "exported methods are never obfuscated, since they could be required by interfaces" |
| endpoints, secret names, env vars | 59 | would rewrite with `-literals` |

So it hides roughly 78% of identifiers and all the literals, and leaves 219
exported names — which for an interface-heavy codebase like this one is the part
that actually describes the architecture.

**The costs that decided it:**
- `runtime.GOROOT` and `debug.ReadBuildInfo` stop working. Ceraa uses neither (0
  references), but the README names `time.LoadLocation` as a casualty and
  `harness/scheduler/scheduler.go` calls it twice.
- Go initialises packages in lexical import order, and garble changes import
  paths, so that order "may change arbitrarily". Ceraa has `init()` functions and
  package-level state — the pending-secret maps, the deny-list prefixes,
  `prompt.System` — which would then initialise in a different order.
- Exported methods stay readable anyway, which is most of the architectural
  detail.
- A pinned supply-chain dependency in the release path, re-verified on every Go
  bump, for a partial win.
- The project states the process "can be reversed given enough effort", and
  published tooling (Mandiant GoStringUngarbler) targets `-literals` specifically.

**The honest position:** the binary is already stripped of the high-value material
— no symbols, no DWARF, no source paths, no commit hash, and no system prompt. What
remains is names, and names are not secrets. The enforcement layer that actually
produces consequences is Tier 3, which ships.

**Revisit only if** the binary is ever distributed to someone who would use it
commercially. It is not, in its current form.

**Theatre — do not bother:** `GOEXPERIMENT`, build-constraint tricks,
debuginfod/symbol server (helps you, and helps them if they get the key),
post-build binutils `strip` (worse than `-s -w`; can corrupt pclntab and
hard-crash the runtime).

---

## 5. Cost work, measured · NEXT

### `fts_search` · DONE

A purpose-built full-text search tool returning **ranked paths only** — no
content, no snippets, ~40 chars per result.

**The correction: this is not a token win. Measured, it is probably a token loss.**

`fts_search` returns paths only, so a search becomes `fts_search` (~200 tokens)
plus a `read` of the chosen file (mean 3,463 chars ≈ 866 tokens) ≈ **1,066
tokens per search**. The 384 search-shaped `bash` calls cost:

```
p25       425 chars ≈  106 tokens
median   2005 chars ≈  501 tokens
p75      2970 chars ≈  742 tokens
p90      8261 chars ≈ 2065 tokens
max      8284 chars ≈ 2071 tokens
total               256,492 tokens
```

Against a median of 501 tokens, the `fts_search`+`read` path at 1,066 is about
**2× worse**. Run all 384 through it: ~409,000 tokens versus 256,492 today —
roughly **60% more**. It only wins on the p90 tail, and only by about 1.9×.
(The ceiling at ~8,265 chars suggests bash output is already capped near 8k, so
the tail is bounded.)

So the justification is **not** input tokens, and this entry was written before
the distribution was measured. The real reasons to do it:

1. **The prompt was lying about the tool surface.** `system.txt:43` said *"There
   are no grep, glob or ls tools"* and line 56 named `rg` — **which is not
   installed on this machine.** The model was told to use a binary that does not
   exist. Fixed.
2. **Ranked candidates beat a wall of grep output.** For a wide search, 20 ranked
   paths plus one targeted read is a better-shaped result than 8,000 chars of
   first-match noise. That is a quality argument and it is the real one.
3. **Speed.** No full-tree scan per query.

**Done.** `search.Follower` keeps the index current from the write, wired through
a new `RunnerConfig.OnFileMutated` that fires once per *successfully completed*
file mutation. Debounced per project, so a turn that rewrites one file three times
costs one index update and indexes the final content. The SQLite DSN gained
`_busy_timeout=5000`, so a background writer waits instead of failing a search with
`SQLITE_BUSY`. The prompt's two wrong lines are corrected: it no longer says there
are no search tools, and it no longer names `rg`, which is not installed here.

Verified end to end: three files written and followed, then searched — each query
returns the right ranked path.

Expect **token-neutral to slightly negative**, accepted for quality and honesty.

Implementation notes: build the index at the tool boundary (`write`,
`edit_line`, `batch_edit_file` → `IndexFile` after the operation; debounced
`IndexDir` after `bash`); add `&_busy_timeout=5000` to the SQLite DSN so a
background writer cannot hard-fail a search with `SQLITE_BUSY`. Verify the index
covers the tree the agent actually runs in before pointing the prompt at it —
`os.Getwd()` at first use is not necessarily the project root.

### Tool-output cap · ALREADY SHIPPED (this entry was wrong)

**Correction: the spill-and-slice design described here already exists.**
`Runner.formatOutput` (`harness/coordinator/runner.go:1529`) does exactly the
proposed thing:

```go
limit := r.cfg.MaxToolResultChars        // 12,000
if limit <= 0 || len(output) <= limit { return output }
// writes the full output to ToolOutputDir/<runID>/<opID>.txt at 0600 (dir 0700)
// returns: "Large tool output saved to <path> (N bytes).\nTail:\n<limit/3 chars>"
```

Full output preserved, tail returned, path given, graceful fallback if storage
fails. Called from `runner.go:1519`, covered by `coordinator_test.go:430`.

The claim that "there is no cap in the live path" came from reading
`buildLLMMessages` and compaction's `ToolOutputMaxChars = 2000` and never looking
at the coordinator. The compaction constant is a *different* thing: it bounds the
text fed to the summarizer.

So the only open question is the threshold. `max_tool_result_chars` is 12,000,
i.e. ~3,000 tokens per result, against a measured median of 1,246 chars and mean
of 2,157. **The cap is barely binding** — it fires on almost nothing, which is why
the 12,000 ceiling in the data looks surprising. Lowering it trades information
for tokens and is a judgement call, not a missing feature:

- Lower to ~4,000 and the tail grows relative to the cap (limit/3), so each
  oversized result costs less while small ones are unaffected.
- Do **not** simply lower it to 2,000 to match compaction: that is a different
  purpose, and matching it would start discarding information the model may need.

**Recommendation: leave the mechanism alone, consider lowering to ~4,000 as a
tuning experiment, and re-measure. No code is required.**

### Cache hit rate — RESOLVED, and the diagnosis was wrong

Earlier this said the cache hit rate was 38.1% and that 25.5M tokens were being
billed at the fresh rate. **Both numbers were artifacts of reading the wrong
level.** There are two usage records and they use opposite conventions:

- `Message.Usage.InputTokens` — **fresh only**, excludes cached
- `Run.Usage.InputTokens` — **total**, includes cached

Dividing cached by the message-level figure gives a flat 50.0% on every turn, which
is not a cache failing; a cache does not miss at exactly half. That was the tell
and it was missed.

**The real figure, from `Run.Usage` over trusted runs:**

| Endpoint | Model | Runs | Rate |
|---|---|---|---|
| `api.x.ai/v1` | grok-4.6 | 11 | **93.9%** |
| `api.x.ai/v1` | grok-4.7 | 2 | 76.4% |
| `agent.minimax.io` | MiniMax-M3 | 3 | 203.1% (impossible — see below) |
| **overall** | | 16 | **92.8%** |

The most recent run is **99.8%** — 3,041,792 of 3,047,190 input tokens cached.
Prompt caching is working essentially perfectly on xAI. **There is no cache
problem, and nothing to fix here.**

**A real bug found on the way.** The MiniMax row reports 203.1%, with cached
exceeding input, which is arithmetically impossible. Cause: some endpoints report
usage as a running total rather than per request, and 9 of 25 runs are flagged
untrusted for exactly that reason. `aggregateCache` is supposed to skip untrusted
runs before summing, and three still got through. `UsageInfo.CacheReadRatio` also
clamps anything above 1 to 1, so this fails silently as a healthy-looking 100%
rather than as an error. **Worth fixing, and it is the only thing left in this
section.**

**The cost is real; it is just not a cache cost.** The token breakdown of the most
recent 3M-token request, from the provider's own accounting:

```
tool_output    2,051,196   75.3%
reasoning        297,716   10.9%
conversation     282,141   10.4%
tools             37,800    1.4%
compaction        25,530    0.9%
system            23,265    0.9%
user               7,380    0.3%
```

Three quarters of every request is tool output, re-billed at ~6% of the fresh
price. This is the same finding as the tool-output cap below, now measured on a
live xAI request rather than inferred from session files, and it is the reason
`max_tool_result_chars` is the lever that matters.

### Rejected, with numbers

- **Hashline / content-anchored edits** (omp claims ~61% fewer output tokens):
  output is **0.4%** of Ceraa's total spend (171,806 of 41,470,517). Edit payload
  is 3,118 tokens across 9 edits in all recorded history. Not worth it.
- **Prompt slimming** (Pi does 595 chars vs Ceraa's 4,660): 1,165 tokens/turn ×
  562 turns ≈ 654,000 = **1.6%** of spend, and the descriptions carry behavioural
  discipline. Real but small and risky. If ever done, use omp's shape: one-liner
  visible, full guidance behind a discoverable surface.
- **Deterministic file-operation record in the compaction summary** (Pi's
  approach): 85 file-tool calls against 452 `bash` calls is a 0.19 ratio, so
  tool-name-keyed extraction sees a fifth of the file work and a
  `python3 - <<'PY'` heredoc is unparseable in principle. Exposure is 7 `write`
  calls total. Also `buildPrompt` feeds the previous summary back inside
  `<prior-summary>`, so anything appended would return to the model and duplicate.
- **Path-aware permission**: 7 writes and 7 edits would ever be gated; prompt
  volume comes from the 452 `bash` calls, which have no path to gate.

---

## 6. Do not touch

**Compaction.** Five compactions across 51 sessions, all landing at message index
1, summaries 339–1658 tokens, all with a populated `## Relevant Files`,
compressing ~13:1 for 5,753 output tokens total. It is working.

The only gap is that fidelity was unmeasurable — the head is deleted, so the
summary is the only witness. Fixed in `7b715a8`: the discarded head is archived
structured to `sessions/<id>.compacted.json`, as a diagnostic that never reaches
the model. Do not redesign the summary. Judge future changes against the archive.
