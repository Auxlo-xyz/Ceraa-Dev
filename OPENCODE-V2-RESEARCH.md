# OpenCode v2 Architecture Research

Status: research documented; durable run-event pilot complete for its narrow scope.

This document records the useful architecture ideas found in the OpenCode v2
branch and maps them to Ceraa. It is deliberately a research plan, not a
request to copy OpenCode or rewrite Ceraa in another language.

## Sources inspected

- Current installed OpenCode CLI: `1.18.33`.
- Existing source: `/workspace/opencode-src`.
- OpenCode v2 research checkout: `/workspace/opencode-v2`.
- OpenCode v2 branch: `2.0`.
- OpenCode v2 commit inspected: `7a6ce05d0` (`2.0 exploration`).

## Progress

- [x] Clone OpenCode v2 for local inspection.
- [x] Compare v1 and v2 at the architecture level.
- [x] Identify typed service boundaries.
- [x] Identify dependency-layer assembly.
- [x] Identify session events and projectors.
- [x] Identify typed protocol and generated-client work.
- [x] Identify cancellation and resource-ownership patterns.
- [x] Identify Ceraa subsystems that could benefit.
- [x] Implement the first durable run-event write path for run start and terminal state.
- [x] Add round-trip and latest-event projector tests.
- [x] Add restart recovery and interrupted-event tests.
- [x] Measure event storage size and rendering consistency.
- [x] Decide whether to expand the pilot into session state.
- [x] Decide `todowrite` compatibility policy: keep the implementation hidden but executable for replay of historical sessions; new runs use goal tools.
- [x] Add a tool-loadout cost test proving hidden replay tools are excluded from the offered schema budget.
- [x] Relocate volatile prompt material out of the standing system prompt.
- [x] Decide against prompt trimming: the embedded prompt is small, cached, and quality-sensitive.

The narrow run-event pilot is complete and is not being expanded into broader session state yet. The implementation deliberately keeps `harness/tool/todowrite.go` as a hidden replay adapter: goal tools are the new planning API, while old recorded `todowrite` calls still resolve and execute. This preserves historical session replay without exposing the retired tool to new model runs.

## Executive view

OpenCode v2 is interesting mainly because it makes lifecycle and state
transitions explicit. The important ideas are not the Effect library itself.
They are:

1. services declare their dependencies and failure types;
2. runtime resources have clear owners and cleanup scopes;
3. durable events can be projected into current views;
4. protocol contracts are centralized and checked;
5. cancellation is part of the service contract;
6. generated clients can detect server/client drift.

Ceraa should borrow the ideas selectively. A complete Effect-style rewrite or a
full event-sourcing migration would add too much risk before a focused pilot has
shown value.

## 1. Typed service boundaries

OpenCode v2 defines services with explicit interfaces and typed operations.
Examples include:

- `packages/opencode/src/auth/index.ts`
- `packages/opencode/src/storage/storage.ts`
- `packages/opencode/src/permission/index.ts`
- `packages/opencode/src/bus/index.ts`

A service states what it can do, what it returns, and how it fails. The
implementation is supplied separately from callers.

### Ceraa mapping

The most useful Ceraa boundaries are:

- `harness/operation`: operation lifecycle and execution;
- `harness/sessionstore`: durable session persistence;
- `harness/coordinator`: model/tool/run orchestration;
- `harness/permission`: approval state;
- `internal/config`: runtime configuration;
- `internal/telegram`: transport and bridge state.

Ceraa already has interfaces and constructor seams in parts of these packages,
but their dependency graph is spread across constructors, callbacks, package
state, and test helpers.

### Possible adaptation

Define a small runtime assembly object rather than introducing a dependency
injection framework:

```go
type Runtime struct {
    Config      *config.Config
    Sessions    sessionstore.Store
    Operations  *operation.Manager
    Tools       *tool.Registry
    Coordinator *coordinator.Runner
    Events      EventSink
}
```

This is a later experiment. The durable event pilot should come first.

## 2. Dependency layers

OpenCode v2 uses explicit layers to assemble services and their dependencies.
This makes production and test wiring visibly different without changing the
service contract.

### Ceraa mapping

Ceraa can use ordinary Go constructors and a small runtime assembly function.
The goal is to make startup ownership clear, not to reproduce Effect's syntax.
Useful questions for each dependency are:

- who creates it;
- who owns it;
- who closes it;
- which tests replace it;
- whether it survives a restart.

### Risk

A broad constructor rewrite would touch CLI, Telegram, TUI, subagents, and
coordinator tests at once. Keep this as a measured follow-up after the event
pilot identifies the real seams.

## 3. Durable events and projectors

This is the highest-priority idea for Ceraa.

OpenCode v2 includes session-entry and projector work in:

- `packages/opencode/src/v2/session-entry.ts`;
- `packages/opencode/src/v2/session.ts`;
- `packages/opencode/src/session/projectors.ts`;
- `packages/opencode/src/session/session.sql.ts`.

The pattern is:

1. persist authoritative entries or events;
2. treat them as the durable history;
3. derive current views through projectors;
4. avoid making every caller mutate a large state object independently.

### Why this matters to Ceraa

Ceraa has durable sessions, operations, tool calls, compaction, permissions,
plans, scheduled work, and restart recovery. These paths can disagree when one
caller updates state and another caller only updates a related projection.

A run event stream could make these transitions explicit:

```text
run.started
message.received
model.called
tool.started
tool.completed
tool.failed
permission.requested
permission.resolved
run.completed
run.cancelled
```

### Narrow pilot

Do not replace the current session store yet. Add an optional durable event
stream for one run lifecycle:

- write `run.started` before the first model call;
- write model and tool transition events around existing operations;
- write a terminal event for completed, failed, or cancelled runs;
- build one read-only projector for current run status;
- compare the projector with existing session and operation state;
- test recovery after a process restart between two events.

The pilot should use existing storage and locking conventions where possible.
It must not put secrets or full provider credentials into events. Event payloads
should contain identifiers, statuses, timestamps, sizes, and safe summaries.

### Success criteria

The pilot is useful if it can answer these questions after restart:

- Which run was active?
- Which tool was last started?
- Did the last tool complete, fail, or remain interrupted?
- Was a permission request awaiting a response?
- Did the run reach a terminal state?

It should also show whether event storage is small enough and whether Telegram
and Mini App projections can consume the same state without duplicate logic.

## 4. Typed protocol schemas

OpenCode v2 has a protocol package using typed endpoint groups and middleware.
Relevant locations include:

- `packages/protocol/src/api.ts`;
- `packages/protocol/src/groups/event.ts`;
- `packages/protocol/src/groups/question.ts`;
- `packages/protocol/src/middleware/authorization.ts`.

### Ceraa mapping

Ceraa has several external or semi-public surfaces:

- Mini App HTTP routes;
- Telegram web control;
- event streams;
- job and schedule projections;
- future clients or ACP integrations.

Their response types currently live close to handlers and UI projections.

### Possible adaptation

Start with shared Go structs in a small `internal/protocol` package for the Mini
App and event API. Add JSON fixture tests before considering code generation.
Generation is only justified once another maintained client exists.

## 5. Cancellation and resource ownership

OpenCode v2 makes cancellation and cleanup part of service behavior. Its plugin
and service APIs carry abort signals, scopes, fibers, and finalizers.

### Ceraa mapping

The relevant Ceraa resources are:

- model calls;
- tool subprocesses;
- browser sessions;
- Telegram polling;
- cloudflared tunnels;
- autonomous continuations;
- child agents;
- scheduled-job timers.

For each resource, document:

- owner;
- creation point;
- cancellation signal;
- cleanup point;
- restart behavior;
- whether cleanup is guaranteed on error.

### Possible adaptation

A small run-scoped resource group could own child processes, timers, and
subscriptions. When a run ends or is cancelled, the group closes them. This is
more practical for Ceraa than adopting a general-purpose effect runtime.

## 6. Centralized and generated contracts

OpenCode v2 has protocol, client, SDK, generated output, and contract checks.
Relevant areas include:

- `packages/protocol`;
- `packages/client`;
- `packages/sdk`;
- `script/generate.ts`.

The main benefit is detecting server/client drift.

### Ceraa recommendation

Do this in stages:

1. shared response structs;
2. route and event contract tests;
3. JSON fixtures;
4. generated clients only after a second real client exists.

A generated pipeline before the protocol stabilizes would add maintenance cost
without proving value.

## Recommended order for Ceraa

1. Durable run events and a read-only projector.
2. Resource ownership and cancellation audit.
3. Small runtime service assembly.
4. Shared Mini App and event protocol structs.
5. Contract tests and generated clients if multiple clients justify them.
6. More formal dependency scopes only if the service graph grows enough to need them.

## Non-goals

- Do not copy Effect wholesale.
- Do not replace the Go implementation with TypeScript.
- Do not rewrite all session persistence before the run-event pilot is measured.
- Do not add editing tools or enlarge the model tool list as part of this work.
- Do not put secrets into durable events.

## Next checkpoint

The run-event pilot is complete for its narrow scope. Before expanding it into
message or tool lifecycle events, measure a real operational need for those
projections. Keep the current session model authoritative, keep event payloads
small and secret-free, and do not add tools merely to expose the event stream.
