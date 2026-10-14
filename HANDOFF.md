# Ceraa Handoff - Memory Cleanup + Cache Plan State

Date: 2026-10-11. Writer: a retiring session. Reader: the next agent or Emperor M.K.

## Objective (owner directive)

Memory works like this, no exceptions:

1. The latest `Memory.md` state is attached to the live run exactly once per turn, as a tail line on the newest user message.
2. The file is updated only when there is something new to extract. Otherwise it is left alone.
3. The loop continues. The file stays lean.

Anything that writes per turn unconditionally, or delivers memory zero or many times per turn, is a bug against this directive.

## Live facts (do not re-derive)

- Repo: `/workspace/development/ceraa`, module `ceraa`, Go 1.27.
- Toolchain: `export PATH=/workspace/.gotool/go/bin:$PATH`, `export CGO_ENABLED=0` (no gcc on host).
- Gate: scoped `gofmt -l main.go cmd harness internal`, `go vet ./...`, `go test -count=1 ./...`. No CI by design.
- Live config: `/workspace/.config/ceraa/config.json` (`memory_delivery=sidekick`, `active_provider=gemini`). Daemon: `/workspace/ceraa/runtime`, binary `/workspace/ceraa/runtime/bin/ceraa`, supervised only via `scripts/ceraa-supervisor.sh` + `ceraa start/stop/restart`. Never kill/nohup.
- Git: `main`, author `Emperor M.K <emperormk01@gmail.com>`, push after every fix.
- Cache evidence: `/workspace/.config/ceraa/logs/bridge.log` (`cacheacct`, `cache req=`). DeepSeek path reports ~99.7% hits within runs; ~1/3 of turns at 0% (new user turn moves the pointerize boundary).
- Disk: `/workspace` filled to 100% this session; reclaimed 1.5G (stale vendored toolchain 783M, `dist/` 72M, local `bin/ceraa`, npm caches 565M). Now ~85%. Do not store weight here.

## Commits this session

- `b37cbf3` "Remove memory.json store, deliver memory from Memory.md only": deleted the ranked store (`harness/memory/store.go` + 4 test files), all prompt blocks, `/memory remove`, dashboard delete, `config.json memory_file`, setup check. 47 files, +491/-4521.
- `11b648a` "Deliver memory once per run as a tail line, retire per-result notes": the correction below. 11 files, +374/-1571.

## The correction (why 11b648a exists)

`b37cbf3` kept two things that contradicted the owner directive:

1. A turn record appended to `Memory.md` on EVERY turn (`Turn completed; request...; tools...`), new details or not. Deleted: `recordTurnMemory`, its call site, `outcomeCounts`, runner-local `truncateRunes`.
2. Sidekick annotations scattered across tool results (many per turn, or zero on tool-less turns). Deleted: `annotate`, `deliver`, `selectFromLog`, the delivered set, seeding (`Seed/Reseed`), `Forget/MarkDeliveredMemory`, `DeliveryReport`, `sidekickNote`, the result-line concatenation, `deliveredseed_test.go`.

What replaced them: `Runner.memoryTailLine()` renders the log tail (blank lines dropped, 800-rune cap, `<memory>` wrapped) and `messages()` suffixes it onto the newest user message text. Read path is `r.sidekick.memTail()`, and the sidekick state exists only in sidekick mode, so its presence IS the delivery switch: prompt/cached modes attach nothing. `sidekick.go` is now ~90 lines: state, constructor, `useMemoryFile`, `memTail`, `defaultMemoryTail`.

Writers left (all gated on new details): extractor (`harness/memory/extract.go`, prompt intact word for word, deduped vs tail, capped) + compaction carry. Surfaces: `/memory` shows tail / `add` appends / `remove` explains append-only; dashboard + Mini App read-only newest 30.

## Memory architecture (current)

- Storage: `Memory.md` at project root, append-only, `harness/memory/memoryfile.go` only writer interface.
- Delivery: exactly once per run, tail of newest user message, sidekick mode only.
- Never in system prompt, never in history, never in stored transcript (tail lives on the request copy; session file untouched - pinned by test).
- Run record: `MemoryDelivery` mode + `MemoryTargetedSent` 1/0 (tail rode or not). `MemoryGeneralSent` always 0.
- `MemoryDelivered` session field + checkpoint `Delivered` sets: still maintained by compaction Carry, now write-never from delivery. Harmless; do not remove without checking `Carry`.

## Cache plan (`cache-first-harness-design.md`) verification state

Read-only verification done, no implementation. Findings:

- Accurate: `auto` gate (`client.go:878`), reasoning replay (`builder.go:195-198`, `client.go:751`), compaction numbers (55/40), `system.txt` 6570 bytes, static tool descriptions.
- Stale in the doc: `runner.go:1373-1405` memory injection (deleted in `b37cbf3`); `registry.go:435-487` schema range (now `toToolDef:132`); pointerize "at capture time" (it is render-time, `builder.go:64`); Ceraa compaction as head replacement (it is a bounded fold with ledger).
- Doc does not know: serialization is already canonical (`encoding/json` sorts keys, tools name-sorted); DeepSeek implicit caching already hits 99.7% within runs; the prefix-shift audit (`prefixaudit.go`) cannot fire across turns (client built per run, `runner.go:709`); `logCachePrefix` exists behind `traceCache` but keyed process-global; upload notes prefix the user prompt (tail, fine).
- Assessment given to owner: plan CAN work, but reorder around latching `pointerizeStaleResults` (the dominant invalidation) rather than log-structured summaries; DeepSeek reasoning volume (486k vs 78k cached) dwarfs cache savings, so add a reasoning budget; baseline Code Assist before claiming wins.
- Owner has NOT yet approved implementation. Open question to owner: revise doc then audit-fix, or audit-fix first.

## Pending (not done)

1. Deploy: the daemon still serves the pre-cleanup binary. Build via `scripts/build.sh`, copy to `/workspace/ceraa/runtime/bin/ceraa`, supervised restart. Owner said "say the word".
2. Cache rollout: awaiting owner decision (see above).
3. Dead exports left deliberately: `harness/memory` `Annotate`, `Brief`, `DeliveryReport`, limits (tested library, harmless); sessionstore `MemoryDelivered` (fold compat).
4. `harness/memory/annotate_test.go` pins `memory.Annotate` (now unused in production). If `Annotate` is ever removed, delete that test with it.

## Test map (new contract pins)

- `memorylog_seam_test.go`: tail rides newest user message once; byte-identical without memory; wire-level tail-only delivery; sidekick built from log alone; no source delivers nothing. Helper `memoryLogSeamRun` returns tool results + user texts + session + runner.
- `memoryfile_sidekick_test.go`: reader oldest-first + bound; default tail derivation; empty/missing reads nothing; prompt/cached attach nothing anywhere; op records stay bare; transcript never stores the tail.
- `sidekick_test.go`: no mode renders a memory block; mode reporting; transcript carries no copies; shared target extractor (`sessionWithOp` lives here, used across files).
- `instructionwiring_test.go`: memory tail + instruction notes are independent channels.

## Gotchas for the next agent

- Tests must not write `Memory.md` into the source tree: `childMemoryFile` returns nil for a rootless factory (pinned by `TestAChildWithoutAProjectRootGetsNoMemoryLog`); the guard exists because this exact shape wrote 3 records into `internal/telegram/` mid-session.
- `messages()` mutates the request copy, never the stored session.
- `New()` with `MemoryFile` set but mode unset parses to cached (default), so no tail. Tests that want the tail must set sidekick mode explicitly.
- `LiveRequest` shares `messages()`: compaction summaries carry the tail bytes too. Deliberate.
- Owner rules: blank lines between everything, never use em dashes (hyphen or colon), explain WHY not WHAT in comments, test the seam, push after every fix, never print remote URLs or tokens.
