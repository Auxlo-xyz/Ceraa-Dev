# Mini App UI: element reference

Everything visual in the Telegram Mini App lives in one file,
[`miniapp/index.html`](../miniapp/index.html): markup lines 504-553, the stylesheet
lines 8-502, and the script lines 555-1489. There is no framework, no build step
for the page, and no component library. An edit is a text edit.

This document and its machine-readable companion
[`miniapp-elements.json`](miniapp-elements.json) are a map of that file so an edit
can be made precisely without running it. The JSON is generated; this prose is
the part you read first.

- Line numbers are 1-based against the file **as of the last regeneration** and
  are correct to the byte. If you edit the page, re-run
  `python3 scripts/extract-miniapp.py` before trusting them again.
- The JSON carries four things the prose does not: every CSS declaration with its
  line, the runtime elements the script builds, the two state machines, and a
  `rendered` block of measured computed styles from a real browser.

## How to regenerate

```
python3 scripts/extract-miniapp.py
```

That rewrites `docs/miniapp-elements.json` from the current
`miniapp/index.html`: the DOM tree, every CSS rule with its line and
declarations, both token blocks, and the elements and functions the script
creates at runtime. It needs only Python 3 and the file.

The `rendered` section is captured separately, from a running surface in
headless Chrome, and folded in when `MINIAPP_COMPUTED` points at that capture.
It is the only part that records what the browser actually resolved — the
user bubble at `rgb(31, 31, 31)` with radius `min(50%, 48px)`, the mascot at
26px, a tool node at 15px — which is the fastest way to tell what a rule
resolved to without a browser to hand.

## The rules that decide any new edit

These are the constraints the current design is built on. Breaking one is a
decision, not a slip.

1. **Tokens, not literals.** Colour, spacing, radius, and motion come from the
   `:root` custom properties (lines 12-35) and their light-scheme overrides
   (38-53). A new rule that hard-codes `#1f1f1f` is wrong even when it matches
   today, because the light scheme would not follow it.
2. **The transcript is flat.** Only the user's own message has a fill
   (`.msg.user .body`, `--fill`). Assistant text, tool cards, and results have no
   background and no box. Stacked grey panels are what this design removed; do not
   reintroduce one per message.
3. **Hairlines for structure.** `#line` (a 1px rule) draws rails, node outlines,
   and top borders. Fills are reserved for the one user bubble.
4. **Accent is scarce.** `--accent` marks the live/running/active state only:
   the run node, the send icon, the focus ring. It is not decoration.
5. **Both schemes are real.** Every colour is a token so
   `prefers-color-scheme: light` needs no branch below line 53.
6. **Reduced motion is honoured.** The `@media (prefers-reduced-motion: reduce)`
   block (484-492) must keep neutralizing new animation.
7. **Focus and disabled are explicit.** `:focus-visible` (58) and
   `button:disabled` (61) are global so no control misses them.
8. **The status pill and the mascot are one thing.** `state()` (908) writes one
   `data-state` to both `#state` and `#face` from the `PHASE` map (898). Do not set
   either independently.

## Elements by region

Selectors are exact. "Box" is the measured size at a 430px viewport.

### Chrome / top bar

| Element | Selector | Line | Notes |
|---|---|---|---|
| Bar | `.bar` | 80 | Flex row of controls; no title. |
| Icon button | `.icon` | 86 | 44px (`--tap`) hit area, `aria-label` on each. |
| Mascot (run state) | `#face` | 136 | 26px rounded box, `overflow:hidden`, holds `/mascot.svg`. |
| Status pill | `#state` | 110 | `role="status"`, `aria-live="polite"`. `::before` is the dot. `:empty` hides it. |
| Connection dot | `.live` | 149 | Text `connecting` / `live` / `reconnecting`; `.on` fills the dot. |

### Session list and scrim

| Element | Selector | Line | Notes |
|---|---|---|---|
| Drawer | `#list` | 156 | `data-open="true|false"`; slides in. |
| Scrim | `#scrim` | 174 | Shown only with the drawer open. |
| Session button | `#list button` | 180 | `[aria-current="true"]` is the open session. |
| Title / meta | `#list .title` / `.meta` | 188/189 | |

### Transcript

| Element | Selector | Line | Notes |
|---|---|---|---|
| Scroll container | `#open` | 192 | Direct children rise in (`#open > *`, 462). |
| Empty state | `.empty-center` | 210 | Hidden once a `.msg` or `h2` exists (`:has`, 201). |
| Idle dashes | `.idle-mark i` | 217 | Three `<i>`; the 2nd is offset. |
| Assistant message | `.msg` + `.msg .body` | 229/230 | No fill. Markdown-rendered. |
| **User message** | `.msg.user .body` | 239 | The only fill (`--fill`); radius `min(50%, 48px)`. |
| Session heading | `#open h2` | — | Fades in. |
| Stats row | `#stats` | 221 | `.k` label / `.v` value. |

### Tool call (a "step")

Built by `toolCard()` (767) so replay and live events are identical.

| Part | Selector | Line | Notes |
|---|---|---|---|
| Card | `.tool` | 250 | `data-s="running|done|error"`. |
| Node | `.tool-node` | 255 | 15px circle; masks the rail behind it. |
| Rail | `.tool:has(+ .tool)::after` | 272 | 1px connector to the next step. |
| Head / name / state | `.tool-head` / `.tool-name` / `.tool-state` | 276/277/281 | `::before` is the state dot. |
| Output | `.tool-out` | 291 | `pre`, `textContent` only, top hairline, `max-height`. |
| Inline error | `.tool-line` | 300 | |

### Thinking

| Element | Selector | Line | Notes |
|---|---|---|---|
| Dots | `.thinking` | 305 | Three `<i>` staggered, plus a `<span>` label. |

### Ask / permission card

| Element | Selector | Line | Notes |
|---|---|---|---|
| Card | `.ask` | 417 | Amber left edge only. |
| Row / buttons | `.ask-row` / `.ask-btn` | 423/424 | Buttons render runtime choices. |

### Markdown bodies

`.msg .body` is filled by `md()`. Its element classes: headings `.mh1`-`.mh4`
(335-337), quote `.mq` (338), rule `.mhr` (346), plus `a`, `code`, `pre`,
`ul/ol/li`, `table/th/td` (321-345). These are produced as HTML strings and
injected via `innerHTML`; tool results are never parsed, always `textContent`.

### Composer

| Element | Selector | Line | Notes |
|---|---|---|---|
| Bar | `#composer` | 351 | Hairline top; pill radius. |
| Input | `#prompt` | 359 | `textarea rows=1`, auto-grows; `#prompt:focus` at 364. |
| Send | `#send` | 365 | Disabled when empty or a run is in flight (`syncSend`, 918). |
| Stop | `#stop` | 374 | Shown only while running; `hidden` otherwise (382). |

### Settings panel

`#panel` (387), `#panel > div` (394), heading, `.field` rows (397),
`.field input[type=text]` (399), `.panel-row` (406), `#panel-msg` (407),
`#secret-list` (408), secrets inputs (536-538).

## The two state machines

Both are attribute-driven so CSS owns the appearance.

**Run state.** `state(text)` (908) looks `text` up in `PHASE` (898) and writes
the result to both `#state` and `#face` as `data-state`. Any unmapped non-empty
string is a failure (`error`). Vocabulary: `idle`, `thinking`, `working`,
`asking`, `done`, `error`. Mascot poses per state are at 143-147; pill colours
at 122-126.

**Tool state.** `setToolState(card, status)` (781) folds the server status into
one of three `data-s` values — `running`, `done`, `error` — and writes a human
word from `TOOL_WORD` (759: `pending→waiting`, `running→running`,
`completed→done`, `canceled→cancelled`, `cancel_requested→stopping`). Node and
label colours are at 264-290.

The server's own `OperationStatus` vocabulary is broader than what CSS renders;
`setToolState` is the single place that folds it, so it is the only thing to
change if a new status appears.

## Motion

Keyframes: `rise` (448, entrance), `fadeIn` (452, headings/stats), `breathe`
(453, status dot), `bob` (457, mascot + thinking dots). All are neutralized by
the reduced-motion block (484-491). Transitions are declared inline on the
elements that need them (e.g. `.icon`, 86).

## Precise edit recipes

These are the edits most likely to be wanted, with exact anchors. Line numbers
are for the current file.

**Change the user's bubble shape or fill.** Only `.msg.user .body` (239).
`background` is `--fill`; `border-radius` is `min(50%, calc(var(--s) * 12))`.
Raising the `* 12` raises the ceiling; the `50%` keeps one-line bubbles pill.

**Change a colour anywhere.** Edit the token in `:root` (12-35) and, if it should
differ in light, in the light block (38-53). Never a raw value in a rule.

**Change the mascot size or corner.** `#face` (136): `width/height`, `border-radius`
(currently 7px), `overflow:hidden`.

**Change the status pill or its dot.** `#state` (110) and `#state::before` (118);
per-state colours 122-126.

**Change the thinking dots.** `.thinking i` (310) and their `:nth-child` delays
(314-315); the shared `bob` keyframe is at 457.

**Change the tool rail.** `.tool:has(+ .tool)::after` (272); the node that masks
it is `.tool-node` (255).

**Add a new message role.** Add a class in `renderSession` (`el("div", "msg" ...)`,
line 850) and give it a rule. Keep the no-fill rule unless it is the user's own
message.

**Change send/stop enable logic.** `syncSend()` (918) and `streaming(on)` (922);
the markup swaps via the `hidden` attribute on `#stop` (382) and `disabled` on
`#send`.

## What this file does not cover

- The Go side that serves these assets: `internal/miniapp/server.go`
  (`resolveAsset`, 501; `handleAsset`, 468).
- The TUI mascot state machine the header mirrors: `internal/tui/mascot.go`.
- The runtime message/status vocabulary: `internal/telegram/agent-bridge.go` and
  `harness/sessionstore/store.go`.