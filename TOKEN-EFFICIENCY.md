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

## 3. Flagged, not shipped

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
the chain is short and stops being right as it grows, which is exactly what
`collapseChain` exists for. Lowering `MaxCheckpointChain` to 3 would cut this
bucket roughly in half and cost one prefix rewrite at the roll, which is paid
once per epoch rather than every request.

- Risk: low-medium. Roll frequency roughly doubles; each roll is a full prefix
  miss. Needs a flag and the cache-prefix trace to confirm the rewrite is the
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

1,642 tokens, 6,570 bytes, 75 lines. It is fully in the cached prefix, so at
$0.02/M it costs $0.0003 per request. Trimming it is not worth the quality risk.

No change recommended. Recorded here so it is not re-proposed: this was on the
original candidate list and the arithmetic removes it.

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

## 4. Gaps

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
- **Validation is green at each commit, not since.** Rerun:
  `gofmt -l . && go vet ./... && go test ./... -count=1`. All four commits were
  pushed through this.