# Token efficiency: baseline, changes, and the flagged list

Measured 2026-10-12 against `chatgpt.com/backend-api/codex` (gpt-5.6-luna), the
live provider, plus all 309 recorded runs for cross-provider context.

## 1. Baseline

Provider-reported usage, 52 Codex runs, priced at the catalog rates the harness
now resolves (`openai/gpt-5.6-luna`): input $0.20/M, cached read $0.02/M, output
$1.20/M.

| Billing type | Tokens | Cost | Share |
|---|---|---|---|
| uncached input | 5,457,648 | $1.0915 | 49.8% |
| cached input | 45,692,416 | $0.9138 | 41.7% |
| output | 153,555 | $0.1843 | 8.4% |
| **total** | | **$2.1896** | |

Cache hit rate 89.3%. Local composition of a Codex request: tool_output 47.5%,
compaction 27.3%, reasoning 15.4% (pre-fix), conversation 5.5%, tools 3.6%,
system 2.2%, user 0.3%.

Two things about that table matter more than the numbers in it.

**Cost was never measurable.** All 327 recorded runs carry
`pricing_status=model_not_found` and `cost.known=false`. Providers report
`gpt-5.6-luna`; the catalog is keyed `openai/gpt-5.6-luna`; the lookup was an
exact map hit. Every cost figure this harness has ever emitted was missing, and
so was the primary metric. Fixed in `fe702ba`.

**The ledger misattributed a fifth of the bill.** The Codex transport
(`codexInput` in `harness/llm/codex.go`) has cases for text, tool calls and tool
results and none for reasoning, so stored reasoning never reaches the provider
on that path. Both the context budget and the per-request breakdown counted it
anyway. Fixed in `0ed31ba` and `f44b56f`.

## 2. Shipped

Four commits, each self-contained, all with tests, all reverted independently.
Two more landed with the compaction review below.

### `426ae27` Stop reporting appends as prefix regressions

`logCachePrefix` fired on every request where the new prefix merely extended the
old one. 742 warnings in the log, 657 of them appends. 88.5% false positive
makes the 85 real regressions unreadable. `classifyPrefixChange` now
distinguishes append from truncation, and `firstShapeChange` returns `""` for
the non-regressions so `cachewarm_test.go:32` keeps its meaning.

No cost change. It buys the ability to see the other 11.5%.

### `0ed31ba` Measure the context budget against the bytes the transport sends

`contextbuilder.Builder.ReasoningReplayed(false)` excludes reasoning from
`EstimateMessagesFor`. `Runner.replaysReasoning()` resolves the transport once
per run alongside the model identity, for the same reason: the answer comes from
the credential store.

Effect: the builder stopped trimming about 20% of real history per request. On
the live session that is roughly 10,000 tokens of history preserved per request,
and it was being dropped to stay inside a 200k window the request was nowhere
near. **This does not lower cost.** It spends more tokens to keep history the
model was being denied. It is a quality fix that the cost baseline was hiding.

### `fe702ba` Resolve catalog prices for the bare model names providers report

`lookupLocked` falls back to an unambiguous bare-name match against
`namespace/name` keys. Ambiguity stays a miss: `openai/x` and `azure/x` both
exist, and a price guessed between them is worse than no price.

Effect: `cost.known` becomes true wherever the catalog has the model. This also
unblocks `cachewarm`, which refused 41 of 45 times with `reason=pricing unusable`
because `CacheEconomics` needs the same prices. That refusal was a
measurement artifact, not an economic decision.

### `f44b56f` Stop charging Codex requests for reasoning it never sends

`EstimateTokenBreakdownFor(messages, tools, replayReasoning)`. The reasoning
bucket is empty on a transport that does not replay it; an assistant turn with
reasoning now attributes to `conversation`, which is where its text was going
anyway.

Effect: no cost change, correct attribution. Every cost-by-source figure read
off this ledger was wrong in the same direction on every non-replaying provider.

### Net

Measured saving from the two that move money: **$0**, because neither was
correcting a cost, they were correcting the instruments that would tell us about
cost. The one material change is that the cost metric now exists and is right.

## 3. Compaction, reviewed after the fact

The first pass measured compaction and flagged it without reading it. That was
the wrong order. Reading the code found the same reasoning-inflation bug in a
third and fourth place, and one thing measurement could not have found at all.

### Shipped: `2b27bd6`, `8d05569`

`estimateMessage` counted `Reasoning` and `ReasoningDetails`, and the Codex
transport sends neither. Four call sites were affected:

- `growthSinceCheckpoint` counted **32,617 tokens where 22,855 had arrived**. That
  is the gate whose stated job is "refuse to fold the same history twice", and
  it was measuring 43% more growth than existed.
- `selectMessageUnits`' keep budget was spent on reasoning, so the un-folded tail
  was smaller than `DefaultKeepTokens = 8000` was written to allow.
- The `EstimatedContext` local fallback reported sessions larger than they are.
- `summariseInBand`'s fit check refuses with "the context cannot carry a
  summary". It could refuse on sessions that fit.

`New` now reads the transport from the provider config it is already handed,
rather than taking a flag each caller must remember. A caller that forgets fails
silently, and the failure is an early fold that costs a summarisation request
every time it fires. `8d05569` gives the two status cards and the refusal check
the same function, because a card whose stated job is to explain whether
compaction ran cannot use a different number than the trigger did.

Every one of these is a **quality** fix. None lowers cost; two of them stop
spending a model request per fold on folds that were premature.

### Not shipped: the fold store is write-only

`RetainFold` writes `fold-<id>.json` into `sessions/folds/`, holding the whole
discarded head with secrets redacted, up to 4 MB per entry. A child agent
traced every consumer:

- `ReadFold` has **no caller outside tests**.
- No `os.Open`, `Glob` or `WalkDir` anywhere targets `folds/`. The miniapp file
  browser is confined to `files/` and `workspace/`; there is no fold endpoint.
- `FoldLedger` is per-`Compactor` in-memory state, trimmed to 8, and the
  Compactor is constructed fresh per run. Only `entry.ID` escapes, and only into
  the filename.

So the comment at `compaction.go:1141`, "without the original messages no later
turn can decompress or verify it", describes a capability nothing implements.
178 KB on disk today, and it grows with every fold.

**Not deleted, deliberately.** The archive sidecar (`*.compacted.json`, 2.5 MB
across three sessions) *is* read, by `recall` and its siblings, so that
one is earning its place. The fold store may still be worth keeping as a
diagnostic you intend to wire up. That is a decision about intent, not about the
code, and it is yours.

### Two open questions I could not settle

**Fold retention scope.** `ArchiveKeep = 2` is applied by `pruneFolds` across
the whole `folds/` directory, which is shared by every session. The constant's
comment says "retained per session"; the implementation is global. With two live
sessions, one silently evicts the other's folds. I started a test for this and
then reverted it: fixing it means changing retention, which interacts with
whether the fold store should exist at all. Solve that first.

**`ArchiveDir = cfg.SessionFile`.** That is a directory path, which is why folds
land in `sessions/folds/`. The name reads like a file path. It works, so I left
it, but it is why the fold directory is shared and why the scoping question
exists.

## 4. Flagged, not shipped

Ranked by share of spend × fraction removable ÷ quality risk.

### A. Reasoning continuity on Codex (largest, hardest)

**16% of the Codex request is reasoning the model wrote and never saw again.**
The harness stores every reasoning block, prices it, budgets against it, and
then drops it at the transport boundary. Per the brief's own item 6, dropping
reasoning items cost one reasoning model 30% on a coding benchmark.

This is the same 16% I just removed from the *budget*. Removing it from the
*request* is a different trade, and a real one.

- Option 1: pass `ReasoningDetails` back as input items. Codex will not accept
  them (no schema for it), so this is not available on this transport.
- Option 2: fold the reasoning into the assistant text at store time. Costs
  tokens, changes the model's own voice, and is a prompt-quality change.
- Option 3: accept the loss and record it as a gap.

Risk: medium-high. It is a quality change with a measurable cost increase.
Validation: paired tasks, same repo state, scored on completion and on
tool-call-error rate. Needs a flag.

### B. Standing checkpoint chain

**27.3% of a Codex request is checkpoint summaries.** Mean 6,444 tokens across
491 requests, max 17,964. `MaxCheckpointChain = 6` at ~2,400 tokens each is
14,400 plus wrappers.

The chain is append-only by design: the bytes ahead of the newest checkpoint
never move, so the provider keeps that stretch warm. That trade is right while
the chain is short and stops being right as it grows, which is the point past
`MaxCheckpointChain` where the next fold consolidates the chain instead of
stacking on it: the roll rides the fold's own summarise request, its
instruction says so (`consolidationClause`), and the fold write drops the
standings from the head, so the extra prefix rewrite is paid at the roll, once
per epoch, rather than every request. Lowering `MaxCheckpointChain` to 3 would
cut this bucket roughly in half.

- Risk: low-medium. Roll frequency roughly doubles; each rolled fold is a full
  prefix miss. Needs the cache-prefix trace to confirm the rewrite is the
  only miss.
- Validation: `cacheacct` hit rate before/after over 20 runs, plus one manual
  epoch-roll observation.

### C. Tool output: 47.5% of the request

`MaxToolResultChars = 12,000` is working: nothing in 458 recorded results
exceeded it. But 42.9% of all tool-result characters land in the 8k-12k band,
and `bash` at n=316 has a median of only 830 chars, so the distribution is
bimodal and long. The long tail is where the money is.

`pointerizeStaleResults` already replaces results behind a checkpoint with a
600-char pointer, and `staleResultChars = 600` is the knob. Lowering it trades
against re-reads, which cost more than they save if the model actually goes back
for the content.

- Risk: medium. This is a quality knob with a direct cost relationship.
- Validation: A/B on cost per completed task, guardrails tool-call errors and
  turns per task.

### D. System prompt: 2.2% of the request

The embedded prompt is 1,642 tokens, 6,570 bytes, and 75 lines. It is fully in
the cached prefix, so at $0.02/M it costs about $0.0003 per request. Trimming
it is not worth the quality risk.

The volatile prompt material is already separated in `harness/coordinator/runner.go`:
identity, the embedded prompt, the workspace block, and approved skills form the
stable cache prefix; the current date is appended after the cache seam. Memory is
not placed in the system prompt. Tests in `workspacecontext_test.go` and
`seamcheck_test.go` pin this boundary.

**Decision: no prompt trimming.** The prompt is small, cached, and performance
sensitive. Keep the exact embedded prompt contract and do not remove guidance
without measured quality evidence.

### E. Subagent prefix sharing

Each `task` child re-sends the full system prompt and the 25-tool catalogue
(4,770 tokens combined) under a different session id, so there is no prefix and
no `prompt_cache_key` sharing. Child runs measured 426,674 tokens of tool output
against 59,026 of tools.

Sharing the cache key across parent and child would let a child read the
parent's warm prefix. `sessionPromptCacheKey` already takes the model config and
session id; passing the parent's key would need the child's request to be a byte
prefix of the parent's, which it is not (the system prompt differs by the role
paragraph). **Likely not achievable as stated.** Recorded as an open question,
not a proposal.

## 5. Volatile prompt placement

Prompt assembly is split at a measured cache seam in
`harness/coordinator/runner.go`. The stable prefix contains the model identity,
the embedded `prompt/system.txt`, the session workspace, and approved skills.
The current date is outside that prefix because it changes daily. Memory is not
injected into the system prompt.

This is intentionally not a second mutable prompt source. The embedded system
prompt stays binary-authoritative. Runtime context is added by the coordinator
only where it must be session-specific.

The seam tests verify that workspace and skill context remain cached, the date
remains outside the cached prefix, and missing optional blocks do not shift the
boundary incorrectly.

## 6. Cache decisions and open measurement work

The cache work is separated into shipped facts and experiments that need paired
measurements. The current safe decisions are:

- Keep the embedded system prompt unchanged. It is small and cached.
- Keep the current cache seam. Stable identity, prompt, workspace, and approved
  skills stay before it; the daily date stays after it.
- Keep the catalogue flat: everything registered is offered to the model. The
  loadout test pins this; the recall_archive alias is the one hidden exception.
- Keep the current tool-result cap and pointerization until a task-quality
  comparison shows a smaller result is safe.
- Keep the checkpoint chain limit unchanged until cache accounting compares the
  extra fold misses against the saved checkpoint tokens.

The next useful cache experiments are not automatic optimizations. They need
controlled runs with the same repository state and task class:

1. Compare checkpoint-chain limits using cache hit rate, cost per completed task,
   turns, and tool-call errors.
2. Compare stale-result pointer sizes using re-read frequency and task quality.
3. Measure reasoning continuity separately on transports that can replay it.
4. Fix or isolate provider accounting when reported cached tokens exceed input
   tokens.

Do not claim a token saving from instrumentation fixes alone. A measurement
correction can change attribution without changing provider usage.

## 7. Gaps

- **Reasoning continuity is unresolved on Codex.** Option 3 above is the current
  state: the model does not get its own reasoning back, and this is a known
  quality cost I am not measuring.
- **No cache-key sharing for subagents.** Explained above; not solved.
- **DeepSeek cache accounting** reports `input=350 cached=14208`, which sums to
  a 1158% hit rate and negative uncached tokens. That endpoint splits its
  reporting. `UsageInfo.ContextTokens()` handles it; the raw log line does not,
  so anything reading the log directly sees nonsense.
- **`OnCompactionDone` failure** has never had its error text captured. I know
  the fold is involved and not what it reports.
- **Race tests have never run.** `gcc` is not installed:
  `cgo: C compiler "gcc" not found`. The concurrent-write paths in archive and
  fold are untested.
- **No concurrency test anywhere in `harness/compaction`.** No `go func`,
  `WaitGroup` or `Parallel` in any of its four test files. `writeArchive` takes
  an flock and `writeFoldAtomic` does not, so concurrent folds in one session
  can race on the sidecar. Race tests cannot confirm this: gcc is absent.
- **Compaction was reviewed after the first report, not before it.** The
  reasoning-inflation bug was in three places; the first pass found two and
  flagged the third by measurement alone. Measure first is not review.